package natsbridge_test

// Lifecycle edge cases of the NATS transport that the contract
// (docs/protocol.md, "NATS transport") does not spell out: two live EAs on
// one node, an EA whose single thread blocks past the heartbeat timeout, an
// EA heartbeat slower than the Server's HeartbeatTimeout, slow consumers
// under the shipped max_pending, and the Go side's *nats.Conn closing under
// an open Server.
//
// Where the contract is silent, a test pins today's behaviour and says so;
// that is a record, not a promise. Where today's behaviour contradicts the
// contract, or is a product gap, the test states the wanted behaviour and is
// skipped with the reason.
//
// As in fault_test.go, synchronisation is by channels, NATS flushes and
// bounded condition waits; no test sleeps to let something happen.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// ---------------------------------------------------------------- helpers

// logSink is a slog.Handler that keeps every record as one line of text.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (l *logSink) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logSink) WithGroup(string) slog.Handler            { return l }
func (l *logSink) Handle(_ context.Context, r slog.Record) error {
	s := r.Level.String() + " " + r.Message
	r.Attrs(func(a slog.Attr) bool { s += " " + a.String(); return true })
	l.mu.Lock()
	l.lines = append(l.lines, s)
	l.mu.Unlock()
	return nil
}

// count returns the number of lines that contain every one of parts.
func (l *logSink) count(parts ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
next:
	for _, s := range l.lines {
		for _, p := range parts {
			if !strings.Contains(s, p) {
				continue next
			}
		}
		n++
	}
	return n
}

// pausingProxy forwards TCP connections to a NATS server. While paused it
// stops reading what the server sends to its clients, as a client that does
// not keep up would, so the server's pending bytes for that client grow
// until max_pending cuts it off. The client-to-server direction is never
// paused.
type pausingProxy struct {
	ln     net.Listener
	target string

	mu     sync.Mutex
	cond   *sync.Cond
	paused bool
	closed bool
	conns  []net.Conn
	wg     sync.WaitGroup
}

func newPausingProxy(t *testing.T, target string) *pausingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pausingProxy{ln: ln, target: target}
	p.cond = sync.NewCond(&p.mu)
	p.wg.Add(1)
	go p.serve()
	t.Cleanup(p.Close)
	return p
}

func (p *pausingProxy) URL() string { return "nats://" + p.ln.Addr().String() }

func (p *pausingProxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		s, err := net.Dial("tcp", p.target)
		if err != nil {
			c.Close()
			continue
		}
		// A small fixed receive buffer (it also turns off autotuning, which
		// on this host may grow to 32 MiB), so that what the client does not
		// read piles up in the server's pending bytes, not in the kernel.
		_ = s.(*net.TCPConn).SetReadBuffer(64 << 10)
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			c.Close()
			s.Close()
			return
		}
		p.conns = append(p.conns, c, s)
		p.wg.Add(2)
		p.mu.Unlock()
		go func() {
			defer p.wg.Done()
			_, _ = io.Copy(s, c)
			s.Close()
			c.Close()
		}()
		go func() {
			defer p.wg.Done()
			p.down(c, s)
		}()
	}
}

// down copies server-to-client, waiting while paused.
func (p *pausingProxy) down(c, s net.Conn) {
	defer c.Close()
	defer s.Close()
	buf := make([]byte, 32<<10)
	for {
		p.mu.Lock()
		for p.paused && !p.closed {
			p.cond.Wait()
		}
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return
		}
		n, err := s.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *pausingProxy) Pause(on bool) {
	p.mu.Lock()
	p.paused = on
	p.mu.Unlock()
	p.cond.Broadcast()
}

// Close stops accepting, closes every forwarded connection and waits for the
// copiers.
func (p *pausingProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	conns := p.conns
	p.mu.Unlock()
	p.cond.Broadcast()
	p.ln.Close()
	for _, c := range conns {
		c.Close()
	}
	p.wg.Wait()
}

// shippedOpts loads docker/nats/nats.conf with users "go" and
// natsbridge.EAUser(node) (testConf), on random local ports, with logging
// off.
func shippedOpts(t *testing.T) (opts *server.Options, eaPass, goPassword string) {
	t.Helper()
	opts = testConf(t, node)
	eaPass, goPassword = eaPassFor(node), goPass
	opts.Host, opts.Port = "127.0.0.1", -1
	opts.Websocket.Host, opts.Websocket.Port = "127.0.0.1", -1
	opts.NoLog, opts.NoSigs = true, true
	return opts, eaPass, goPassword
}

// acceptWithin is acceptNoCleanup with a message that says what was expected.
func acceptWithin(t *testing.T, srv *natsbridge.Server, d time.Duration, what string) *mt5.Terminal {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatalf("%s: Accept: %v", what, err)
	}
	return term
}

// assertClosedNow fails unless term is already closed with ErrClosed.
func assertClosedNow(t *testing.T, term *mt5.Terminal, what string) {
	t.Helper()
	select {
	case <-term.Done():
		if !errors.Is(term.Err(), mt5.ErrClosed) {
			t.Fatalf("%s: Err() = %v, want ErrClosed", what, term.Err())
		}
	default:
		t.Fatalf("%s: still open", what)
	}
}

// ------------------------------------------------ two live EAs on one node

// Two GoBridge EAs on the same node at the same time: two terminals logged
// in to the same account, or two without a login, which both resolve to
// "default". The contract does not cover this misconfiguration. The test
// pins what happens today so that it is visible, and so that a fix (for
// example detecting the conflict) has to change these assertions on
// purpose. None of it is a promise:
//
//   - both_execute: the EA subscribes to gomql5.<node>.rpc without a queue
//     group, so every request runs on both EAs and the first reply wins. An
//     order_send would trade twice. Events carry no session, so the other
//     EA's ticks reach the current Terminal.
//   - flap: with both EAs heartbeating, each hello of the other session is a
//     "new session". The node flaps between two Terminals, each one
//     replacing the one before (closed with ErrClosed before Accept offers
//     the next). At most one Terminal of the node is open at any time, and
//     no replaced Terminal keeps its event subscription.
func TestTwoEAsOnOneNode(t *testing.T) {
	const shared = "default"

	t.Run("both_execute", func(t *testing.T) {
		url := runNATS(t, 0)
		srv := newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1})
		executed := make(chan string, 4) // session of each EA that ran the order
		mk := func() *mt5test.NATSFakeEA {
			ea := mt5test.NewNATS(shared)
			sess := ea.Hello.Session
			ea.Handlers[mt5.MethodOrderSend] = func(map[string]any) (any, *protocol.Error) {
				executed <- sess
				return map[string]any{"retcode": 10009, "comment": sess}, nil
			}
			return ea
		}
		a, b := mk(), mk()
		connectEA(t, url, a)
		termA := accept(t, srv)
		connectEA(t, url, b)
		termB := accept(t, srv)
		if termB.Hello().Session != b.Hello.Session {
			t.Fatalf("second Terminal has session %s, want %s", termB.Hello().Session, b.Hello.Session)
		}
		assertClosedNow(t, termA, "Terminal of the first EA when the second EA's session was offered")

		// One call; no hellos are sent any more, so termB stays current.
		var res map[string]any
		if err := termB.Call(context.Background(), mt5.MethodOrderSend, map[string]any{"symbol": "EURUSD"}, &res); err != nil {
			t.Fatalf("order_send: %v", err)
		}
		if c := res["comment"]; c != a.Hello.Session && c != b.Hello.Session {
			t.Fatalf("order_send result from unknown session: %v", res)
		}
		ran := map[string]bool{}
		timeout := time.After(5 * time.Second)
		for len(ran) < 2 {
			select {
			case s := <-executed:
				ran[s] = true
			case <-timeout:
				t.Fatalf("one order_send ran on %d EA(s) %v, want both: today the node's rpc subject has two plain subscribers", len(ran), ran)
			}
		}

		// A tick from the replaced EA reaches the current Terminal.
		if err := a.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": 7}); err != nil {
			t.Fatal(err)
		}
		select {
		case tk, ok := <-termB.Ticks():
			if !ok || tk.TimeMsc != 7 {
				t.Fatalf("tick %+v (open %v), want time_msc 7 from the other EA", tk, ok)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the other EA's tick did not reach the current Terminal: events now tell sessions apart")
		}
	})

	t.Run("flap", func(t *testing.T) {
		url := runNATS(t, 0)
		nc := dial(t, url)
		srv, err := natsbridge.NewServer(nc, natsbridge.Config{
			HeartbeatTimeout: time.Minute,
			Config:           mt5.Config{PingInterval: time.Minute},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
		a, b := mt5test.NewNATS(shared), mt5test.NewNATS(shared)
		a.HeartbeatInterval, b.HeartbeatInterval = 10*time.Millisecond, 10*time.Millisecond
		connectEA(t, url, a)
		connectEA(t, url, b)

		const rounds = 20
		seen := map[string]int{}
		var prev *mt5.Terminal
		for i := range rounds {
			term := acceptWithin(t, srv, 5*time.Second, fmt.Sprintf("round %d: the node flaps to the other session", i))
			h := term.Hello()
			if h.Node != shared || (h.Session != a.Hello.Session && h.Session != b.Hello.Session) {
				t.Fatalf("round %d: accepted %s/%s", i, h.Node, h.Session)
			}
			if prev != nil {
				assertClosedNow(t, prev, fmt.Sprintf("round %d: previous Terminal of the node", i))
			}
			seen[h.Session]++
			prev = term
		}
		if seen[a.Hello.Session] < 3 || seen[b.Hello.Session] < 3 {
			t.Fatalf("in %d accepts the node did not flap between both sessions: %v", rounds, seen)
		}

		// Stop both EAs, then the Server. Every Terminal must have released
		// its event subscription: nothing may be left on the connection.
		a.Close()
		b.Close()
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := srv.Close(); err != nil {
			t.Fatal(err)
		}
		waitDone(t, prev, 5*time.Second)
		eventually(t, 5*time.Second, func() bool { return nc.NumSubscriptions() == 0 }, func() string {
			return fmt.Sprintf("%d subscriptions left on the Go connection after Close: a replaced Terminal kept its event subscription", nc.NumSubscriptions())
		})
	})
}

// ------------------------------------------------ blocked EA thread

// The EA is alive, but its single MQL5 thread is busy with one request (a
// long copy_ticks_range or history call) for longer than HeartbeatTimeout,
// so its hellos stop; then the request finishes and the hellos resume with
// the same session.
//
// The contract does not say whether a timed-out session may come back. This
// pins today's answer:
//   - the heartbeat timeout closes the Terminal with ErrClosed, and the call
//     in flight fails with ErrClosed at once, although the EA still runs the
//     request to the end. For order_send, ErrClosed does not mean "not
//     executed";
//   - the next hello of the same (node, session) is a new Terminal, offered
//     by Accept again (renew tick subscriptions on it, as after a new
//     session). Its calls get their own results, not the late response.
//
// The EA side (its tick subscriptions survive this, since the EA never sees
// the timeout) is outside a Go test.
func TestBlockedEAHeartbeatTimeoutSameSessionReturns(t *testing.T) {
	checkLeaks := leakCheck(t)
	ns := startNATS(t, localOpts(-1))
	url := ns.ClientURL()
	goNC, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
		HeartbeatTimeout: 300 * time.Millisecond,
		Config:           mt5.Config{PingInterval: time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}

	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 50 * time.Millisecond
	ea.SingleThreaded = true
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	ea.Handlers[mt5.MethodCopyTicksRange] = func(map[string]any) (any, *protocol.Error) {
		once.Do(func() { close(entered) })
		<-release
		defer close(finished)
		return []any{}, nil
	}
	ea.Handlers["echo"] = func(r map[string]any) (any, *protocol.Error) { return r["n"], nil }
	if err := ea.Connect(url); err != nil {
		t.Fatal(err)
	}
	term1 := acceptNoCleanup(t, srv, 5*time.Second)
	// Healthy first: more than 2 x the timeout of hellos keeps it open.
	waitHellos(t, url, ea.Hello.Session, 13, 5*time.Second)
	assertOpen(t, term1)

	callErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		callErr <- term1.Call(ctx, mt5.MethodCopyTicksRange, map[string]any{"symbol": "EURUSD"}, nil)
	}()
	waitFor(t, entered, 5*time.Second, "slow request reaches the EA")

	// The handler holds the EA's thread: no hellos, so the heartbeat timeout
	// closes the Terminal while the call is in flight.
	waitDone(t, term1, 5*time.Second)
	select {
	case err := <-callErr:
		if !errors.Is(err, mt5.ErrClosed) {
			t.Fatalf("in-flight call: err = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call did not end when its Terminal closed")
	}

	// The EA finishes the request it was given, then its hellos resume.
	close(release)
	waitFor(t, finished, 5*time.Second, "EA finishes the slow request")
	term2 := acceptWithin(t, srv, 5*time.Second, "the returning (node, session) is offered again")
	if term2 == term1 {
		t.Fatal("Accept returned the closed Terminal")
	}
	if term2.Hello().Session != ea.Hello.Session || term2.RemoteAddr().String() != term1.RemoteAddr().String() {
		t.Fatalf("returning session offered as %s, want the same (node, session) %s", term2.RemoteAddr(), term1.RemoteAddr())
	}
	var n int
	if err := term2.Call(context.Background(), "echo", map[string]any{"n": 7}, &n); err != nil || n != 7 {
		t.Fatalf("echo on the new Terminal: n = %d, err = %v, want 7", n, err)
	}
	waitHellos(t, url, ea.Hello.Session, 13, 5*time.Second)
	assertOpen(t, term2)
	assertClosedNow(t, term1, "timed-out Terminal")

	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term2, 5*time.Second)
	ea.Close()
	goNC.Close()
	stopNATS(ns)
	checkLeaks()
}

// ------------------------------------------------ EA heartbeat vs HeartbeatTimeout

// An EA whose hello period is longer than an explicit Config.HeartbeatTimeout
// (GOBRIDGE_HEARTBEAT_MS=10000 against HeartbeatTimeout 6 s, scaled down here
// to 300 ms against 50 ms). An explicit timeout wins over the hello's
// heartbeat_ms (300 here), so the healthy Terminal is closed with ErrClosed
// before every hello, the next hello of the same session is offered by
// Accept as a new Terminal, and each round logs a heartbeat-timeout warning:
// the log is the only place the mismatch shows. With HeartbeatTimeout left
// at 0 the timeout follows the hello (TestEAHeartbeatAboveDefaultTimeout).
func TestEAHeartbeatSlowerThanTimeout(t *testing.T) {
	logs := &logSink{}
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 300 * time.Millisecond
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{
		HeartbeatTimeout: 50 * time.Millisecond,
		Config:           mt5.Config{PingInterval: time.Minute, Logger: slog.New(logs)},
	})
	connectEA(t, url, ea)

	const rounds = 4
	var prev *mt5.Terminal
	for i := range rounds {
		term := acceptWithin(t, srv, 5*time.Second, fmt.Sprintf("round %d: the next hello of the timed-out session is offered", i))
		if term.Hello().Session != ea.Hello.Session {
			t.Fatalf("round %d: session %s, want %s", i, term.Hello().Session, ea.Hello.Session)
		}
		if prev != nil {
			assertClosedNow(t, prev, fmt.Sprintf("round %d: previous Terminal of the same session", i))
		}
		// Closed again before the next hello is due.
		waitDone(t, term, 5*time.Second)
		prev = term
	}
	eventually(t, 5*time.Second, func() bool {
		return logs.count("WARN", "natsbridge: heartbeat timeout", "node="+node, "session="+ea.Hello.Session) >= rounds
	}, func() string {
		return fmt.Sprintf("%d heartbeat-timeout warnings for %s/%s, want >= %d; log:\n%s", logs.count("WARN", "natsbridge: heartbeat timeout"),
			node, ea.Hello.Session, rounds, strings.Join(logs.lines, "\n"))
	})
}

// docs/protocol.md ("NATS transport", Lifecycle) says a Terminal is closed
// when its heartbeats stop for 3 x InpHeartbeatMs, which the hello carries as
// heartbeat_ms. With GOBRIDGE_HEARTBEAT_MS=7000 a default Server must
// therefore wait 21 s, not DefaultHeartbeatTimeout (6 s): the healthy
// Terminal stays open across its first heartbeat and is not offered again.
// Real time on purpose (about 7 s): the EA's own 7 s heartbeat is the clock.
func TestEAHeartbeatAboveDefaultTimeout(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 7 * time.Second
	url, srv, term := setup(t, natsbridge.Config{}, ea)
	waitHellos(t, url, ea.Hello.Session, 1, 20*time.Second)
	assertOpen(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if again, err := srv.Accept(ctx); err == nil {
		t.Fatalf("healthy EA with a 7 s heartbeat offered again as %s: the Terminal was closed by the 6 s timeout", again.RemoteAddr())
	}
}

// The timeout each Terminal gets from Config.HeartbeatTimeout and its first
// hello's heartbeat_ms, as the Server logs it on creating the Terminal. An
// explicit HeartbeatTimeout wins; otherwise 3 x heartbeat_ms in
// [MinHeartbeatMs, MaxHeartbeatMs]; otherwise DefaultHeartbeatTimeout, with
// a warning unless the key is absent (an EA from before heartbeat_ms) or
// null. A present 0 is out of range like any other: it is warned.
func TestHeartbeatTimeoutFromHello(t *testing.T) {
	def := natsbridge.DefaultHeartbeatTimeout
	for _, c := range []struct {
		name string
		cfg  time.Duration // Config.HeartbeatTimeout
		ms   int           // hello heartbeat_ms (0: key absent, unless raw)
		want time.Duration
		warn bool
		raw  string // the heartbeat_ms JSON value sent instead of ms
	}{
		{"absent", 0, 0, def, false, ""},
		{"present 0", 0, 0, def, true, "0"},
		{"null", 0, 0, def, false, "null"},
		{"explicit timeout wins over a present 0", time.Minute, 0, time.Minute, false, "0"},
		{"EA default 2000", 0, 2000, 6 * time.Second, false, ""},
		{"7000", 0, 7000, 21 * time.Second, false, ""},
		{"minimum", 0, natsbridge.MinHeartbeatMs, 300 * time.Millisecond, false, ""},
		{"maximum", 0, natsbridge.MaxHeartbeatMs, 30 * time.Minute, false, ""},
		{"below minimum", 0, natsbridge.MinHeartbeatMs - 1, def, true, ""},
		{"above maximum", 0, natsbridge.MaxHeartbeatMs + 1, def, true, ""},
		{"negative", 0, -2000, def, true, ""},
		{"3 x ms overflows int64 ns", 0, 1 << 62, def, true, ""},
		{"explicit timeout wins", time.Minute, 7000, time.Minute, false, ""},
		{"explicit timeout wins over a bad value", time.Minute, -1, time.Minute, false, ""},
		{"disabled", -1, 7000, -1, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := &logSink{}
			ea := mt5test.NewNATS(node)
			ea.Hello.HeartbeatMs = c.ms
			url := runNATS(t, 0)
			srv := newServer(t, url, natsbridge.Config{
				HeartbeatTimeout: c.cfg,
				Config:           mt5.Config{PingInterval: time.Minute, Logger: slog.New(logs)},
			})
			if c.raw == "" {
				connectEA(t, url, ea)
			} else {
				// The fake EA leaves out a heartbeat_ms of 0; send this
				// hello as bytes, with the key spelled out.
				b := helloBytes(t, ea.Hello)
				b = append(b[:len(b)-1], `,"heartbeat_ms":`+c.raw+`}`...)
				nc := dial(t, url)
				if err := nc.Publish(natsbridge.HelloSubject(node), b); err != nil {
					t.Fatal(err)
				}
			}
			term := acceptWithin(t, srv, 5*time.Second, "the connect hello")
			if got := term.Hello().HeartbeatMs; got != c.ms {
				t.Fatalf("Hello().HeartbeatMs = %d, want %d", got, c.ms)
			}
			sess := "session=" + ea.Hello.Session
			if n := logs.count("DEBUG natsbridge: new terminal", sess, "heartbeat_timeout="+c.want.String()); n != 1 {
				t.Fatalf("%d new-terminal lines with heartbeat_timeout=%s, want 1; log:\n%s", n, c.want, strings.Join(logs.lines, "\n"))
			}
			warn := logs.count("WARN natsbridge: hello heartbeat_ms out of range", sess, "heartbeat_ms="+strconv.Itoa(c.ms))
			if want := map[bool]int{false: 0, true: 1}[c.warn]; warn != want {
				t.Fatalf("%d out-of-range warnings, want %d; log:\n%s", warn, want, strings.Join(logs.lines, "\n"))
			}
		})
	}
}

// The hello-derived timeout drives the timer: a hello with heartbeat_ms 100
// and no further hellos is closed after 300 ms, long before the 6 s default
// (silent); the same period with the EA beating every 100 ms keeps the
// Terminal open, so every later hello resets the timer to 300 ms as well.
func TestHeartbeatTimeoutFromHelloFires(t *testing.T) {
	t.Run("silent", func(t *testing.T) {
		logs := &logSink{}
		ea := mt5test.NewNATS(node)
		ea.Hello.HeartbeatMs = natsbridge.MinHeartbeatMs
		url := runNATS(t, 0)
		srv := newServer(t, url, natsbridge.Config{Config: mt5.Config{PingInterval: time.Minute, Logger: slog.New(logs)}})
		connectEA(t, url, ea)
		term := acceptWithin(t, srv, 5*time.Second, "the connect hello")
		waitDone(t, term, natsbridge.DefaultHeartbeatTimeout/2)
		if n := logs.count("WARN natsbridge: heartbeat timeout", "session="+ea.Hello.Session, "after=300ms"); n != 1 {
			t.Fatalf("%d heartbeat-timeout warnings with after=300ms, want 1; log:\n%s", n, strings.Join(logs.lines, "\n"))
		}
	})
	t.Run("beating", func(t *testing.T) {
		ea := mt5test.NewNATS(node)
		ea.HeartbeatInterval = time.Duration(natsbridge.MinHeartbeatMs) * time.Millisecond
		url, srv, term := setup(t, natsbridge.Config{}, ea)
		if got := term.Hello().HeartbeatMs; got != natsbridge.MinHeartbeatMs {
			t.Fatalf("Hello().HeartbeatMs = %d, want %d (from HeartbeatInterval)", got, natsbridge.MinHeartbeatMs)
		}
		// 10 heartbeats: at least 900 ms, three times the 300 ms timeout.
		waitHellos(t, url, ea.Hello.Session, 10, 10*time.Second)
		assertOpen(t, term)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if again, err := srv.Accept(ctx); err == nil {
			t.Fatalf("beating EA offered again as %s", again.RemoteAddr())
		}
	})
	// The later hellos reset the timer to the hello-derived 300 ms, not to
	// the 6 s default: once the beats stop, the Terminal closes 300 ms after
	// the last hello, well inside half the default.
	t.Run("beating then silent", func(t *testing.T) {
		logs := &logSink{}
		ea := mt5test.NewNATS(node)
		ea.HeartbeatInterval = time.Duration(natsbridge.MinHeartbeatMs) * time.Millisecond
		url := runNATS(t, 0)
		srv := newServer(t, url, natsbridge.Config{Config: mt5.Config{PingInterval: time.Minute, Logger: slog.New(logs)}})
		connectEA(t, url, ea)
		term := acceptWithin(t, srv, 5*time.Second, "the connect hello")
		waitHellos(t, url, ea.Hello.Session, 3, 10*time.Second)
		assertOpen(t, term)
		ea.StopHeartbeat()
		waitDone(t, term, natsbridge.DefaultHeartbeatTimeout/2)
		if n := logs.count("WARN natsbridge: heartbeat timeout", "session="+ea.Hello.Session, "after=300ms"); n != 1 {
			t.Fatalf("%d heartbeat-timeout warnings with after=300ms, want 1; log:\n%s", n, strings.Join(logs.lines, "\n"))
		}
	})
	// The timeout is fixed by the session's first hello: later hellos of the
	// session that carry another heartbeat_ms only reset the timer to it.
	// The three hellos go out back to back on one connection, so Go handles
	// them in order, long before the first one's 600 ms run out. Then the
	// EA is silent: the Terminal closes 600 ms after the last hello, not the
	// 21 s the later hellos' heartbeat_ms would give.
	t.Run("later hellos keep the first timeout", func(t *testing.T) {
		logs := &logSink{}
		url := runNATS(t, 0)
		srv := newServer(t, url, natsbridge.Config{Config: mt5.Config{PingInterval: time.Minute, Logger: slog.New(logs)}})
		h := mt5test.NewNATS(node).Hello
		nc := dial(t, url)
		for _, ms := range []int{200, 7000, 7000} {
			h.HeartbeatMs = ms
			if err := nc.Publish(natsbridge.HelloSubject(node), helloBytes(t, h)); err != nil {
				t.Fatal(err)
			}
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		term := acceptWithin(t, srv, 5*time.Second, "the first hello")
		waitDone(t, term, natsbridge.DefaultHeartbeatTimeout/2)
		sess := "session=" + h.Session
		if n := logs.count("WARN natsbridge: heartbeat timeout", sess, "after=600ms"); n != 1 {
			t.Fatalf("%d heartbeat-timeout warnings with after=600ms, want 1; log:\n%s", n, strings.Join(logs.lines, "\n"))
		}
		if n := logs.count("DEBUG natsbridge: new terminal", sess); n != 1 {
			t.Fatalf("%d new-terminal lines, want 1 (the later hellos are the same session); log:\n%s", n, strings.Join(logs.lines, "\n"))
		}
	})
}

// ------------------------------------------------ slow consumers (max_pending)

// nats-server cuts a client off as a slow consumer when more than
// max_pending bytes wait to be written to it. The shipped nats.conf sets 64
// MiB, two maximum-size messages. A pausing proxy plays the client that
// does not keep up; the server's own slow-consumer counter shows the cut.
//
//   - go_cut_off: three near-32 MiB responses arrive at the Go connection
//     at once. The server cuts Go off; nats.go reconnects. A response the
//     server had already written before the cut still arrives (on this host
//     the kernel holds about one). The calls whose responses were dropped
//     end at their own deadline (DeadlineExceeded, not ErrClosed): the EA is
//     not gone. The same Terminal stays open and works after the reconnect.
//   - ea_cut_off: Go pipelines 1 MiB requests faster than the EA reads them.
//     The server cuts the EA off; like GoBridge.mq5, it comes back on a new
//     connection with a new session. The old Terminal is closed with
//     ErrClosed by whichever comes first: a request that finds no subscriber
//     while the EA is away ("no responders"), or the new session. Every call
//     still in flight on it then ends at once with ErrClosed, long before its
//     deadline, unless it was answered. The Go connection is not affected. An answer can come from the new
//     session: a request of the old Terminal that was still on its way when
//     the new EA subscribed to the node's rpc subject runs there, because
//     the subject has no session. The test allows that and logs it.
func TestSlowConsumerShippedMaxPending(t *testing.T) {
	t.Run("go_cut_off", func(t *testing.T) {
		opts, eaPass, goPass := shippedOpts(t)
		if opts.MaxPending != 64<<20 || opts.MaxPayload != 32<<20 {
			t.Fatalf("nats.conf max_pending %d, max_payload %d: this test is written for 64 MiB and 32 MiB", opts.MaxPending, opts.MaxPayload)
		}
		ns := startNATS(t, opts)
		t.Cleanup(func() { stopNATS(ns) })
		px := newPausingProxy(t, ns.Addr().String())

		goEv := newConnEvents()
		goNC, err := nats.Connect(px.URL(), goEv.options(nats.UserInfo("go", goPass))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(goNC.Close)
		srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
			HeartbeatTimeout: time.Minute,
			Config:           mt5.Config{PingInterval: time.Minute},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })

		// 30 MiB of JSON string, built once; the fake marshals the response
		// around it.
		big := json.RawMessage(`"` + strings.Repeat("x", 30<<20) + `"`)
		ea := mt5test.NewNATS(node)
		ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return big, nil }
		if err := ea.Connect(ns.ClientURL(), nats.UserInfo(natsbridge.EAUser(node), eaPass)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea.Close() })
		term := acceptNoCleanup(t, srv, 5*time.Second)
		t.Cleanup(func() { term.Close() })

		px.Pause(true)
		const calls = 3
		// The cut comes after about 1.3 s with -race (the fake marshals each
		// response); the lost calls end at this deadline, which is the test's
		// running time.
		const deadline = 8 * time.Second
		errs := make(chan error, calls)
		for range calls {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), deadline)
				defer cancel()
				errs <- term.Call(ctx, "big", nil, nil)
			}()
		}
		eventually(t, deadline-time.Second, func() bool { return ns.NumSlowConsumersClients() >= 1 }, func() string {
			return fmt.Sprintf("no slow consumer after %d x 30 MiB responses to a client that reads nothing (max_pending %d)", calls, opts.MaxPending)
		})
		px.Pause(false)
		waitFor(t, goEv.disconnected, 5*time.Second, "Go client cut off")
		waitFor(t, goEv.reconnected, 10*time.Second, "Go client reconnect")

		ok, lost := 0, 0
		for i := range calls {
			select {
			case err := <-errs:
				switch {
				case err == nil:
					ok++
				case errors.Is(err, context.DeadlineExceeded):
					lost++
				default:
					t.Fatalf("call %d across the cut: err = %v, want DeadlineExceeded (or success)", i, err)
				}
			case <-time.After(deadline + 5*time.Second):
				t.Fatalf("call %d did not end at its deadline", i)
			}
		}
		if lost == 0 {
			t.Fatalf("all %d calls succeeded: no response was dropped by the cut", calls)
		}
		t.Logf("calls across the cut: %d answered, %d lost (DeadlineExceeded)", ok, lost)
		assertOpen(t, term)
		if err := goNC.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatalf("Ping on the same Terminal after the reconnect: %v", err)
		}
	})

	t.Run("ea_cut_off", func(t *testing.T) {
		opts, eaPass, goPass := shippedOpts(t)
		if opts.MaxPending != 64<<20 {
			t.Fatalf("nats.conf max_pending %d: this test is written for 64 MiB", opts.MaxPending)
		}
		ns := startNATS(t, opts)
		t.Cleanup(func() { stopNATS(ns) })
		px := newPausingProxy(t, ns.Addr().String())

		goEv := newConnEvents()
		goNC, err := nats.Connect(ns.ClientURL(), goEv.options(nats.UserInfo("go", goPass))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(goNC.Close)
		srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
			HeartbeatTimeout: time.Minute,
			Config:           mt5.Config{PingInterval: time.Minute},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })

		var executed atomic.Int64 // pad requests the first EA ran
		ea := mt5test.NewNATS(node)
		ea.Handlers["pad"] = func(map[string]any) (any, *protocol.Error) { executed.Add(1); return true, nil }
		eaClosed := make(chan struct{})
		// Like GoBridge.mq5, the EA does not keep its session across
		// connections: no reconnect on this connection.
		if err := ea.Connect(px.URL(), nats.UserInfo(natsbridge.EAUser(node), eaPass), nats.NoReconnect(),
			nats.ClosedHandler(func(*nats.Conn) { close(eaClosed) })); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea.Close() })
		term1 := acceptNoCleanup(t, srv, 5*time.Second)
		t.Cleanup(func() { term1.Close() })

		px.Pause(true)
		const calls = 100 // 100 x 1 MiB > 64 MiB pending + kernel buffers
		const deadline = time.Minute
		pad := strings.Repeat("p", 1<<20)
		errs := make(chan error, calls)
		for range calls {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), deadline)
				defer cancel()
				errs <- term1.Call(ctx, "pad", map[string]any{"pad": pad}, nil)
			}()
		}
		eventually(t, 30*time.Second, func() bool { return ns.NumSlowConsumersClients() >= 1 }, func() string {
			return fmt.Sprintf("no slow consumer after %d x 1 MiB requests to an EA that reads nothing (max_pending %d)", calls, opts.MaxPending)
		})
		px.Pause(false)
		waitFor(t, eaClosed, 10*time.Second, "EA connection cut off")

		// The EA reconnects with a new session.
		var executed2 atomic.Int64 // pad requests of the old Terminal the new EA ran
		ea2 := mt5test.NewNATS(node)
		ea2.Handlers["pad"] = func(map[string]any) (any, *protocol.Error) { executed2.Add(1); return true, nil }
		if err := ea2.Connect(ns.ClientURL(), nats.UserInfo(natsbridge.EAUser(node), eaPass)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea2.Close() })
		term2 := acceptNoCleanup(t, srv, 5*time.Second)
		t.Cleanup(func() { term2.Close() })
		if term2.Hello().Session != ea2.Hello.Session {
			t.Fatalf("accepted session %s, want the new session %s", term2.Hello().Session, ea2.Hello.Session)
		}
		assertClosedNow(t, term1, "old Terminal when the new session was offered")

		ok, closed := 0, 0
		end := time.After(5 * time.Second)
		for i := range calls {
			select {
			case err := <-errs:
				switch {
				case err == nil:
					ok++
				case errors.Is(err, mt5.ErrClosed):
					closed++
				default:
					t.Fatalf("in-flight call %d: err = %v, want ErrClosed (or success)", i, err)
				}
			case <-end:
				t.Fatalf("%d of %d in-flight calls still running 5s after the new session replaced their Terminal (deadline %v)", calls-i, calls, deadline)
			}
		}
		if closed == 0 {
			t.Fatalf("all %d calls succeeded: the EA was not cut off before answering", calls)
		}
		if int64(ok) > executed.Load()+executed2.Load() {
			t.Fatalf("%d calls succeeded but the EAs ran %d", ok, executed.Load()+executed2.Load())
		}
		select {
		case <-goEv.disconnected:
			t.Fatal("the Go connection was cut off too")
		default:
		}
		if _, err := term2.Ping(context.Background()); err != nil {
			t.Fatalf("Ping on the new session: %v", err)
		}
		t.Logf("in-flight calls: %d answered, %d ErrClosed; the old EA ran %d, the new session ran %d", ok, closed, executed.Load(), executed2.Load())
	})
}

// ------------------------------------------------ Go connection closed for good

// The Go side's *nats.Conn closes for good while the Server is open: the
// caller closes it (the caller owns nc), or its reconnect attempts run out
// (here: the proxy in front of the server goes away, while the EAs stay
// connected). Pinned today:
//   - a call in flight fails at once with ErrClosed (nats.go releases its
//     pending requests with ErrConnectionClosed, which RoundTrip maps), and
//     its Terminal closes with ErrClosed, long before HeartbeatTimeout;
//   - a new call on another Terminal does the same;
//   - Accept returns an error matching mt5.ErrServerClosed and
//     nats.ErrConnectionClosed (the Server watches nc for CLOSED);
//   - Server.Close afterwards returns nil promptly, and nothing leaks.
//
// TestAcceptReturnsWhenConnCloses covers the idle Terminal and a waiting Accept.
func TestConnClosedUnderServer(t *testing.T) {
	cases := []struct {
		name string
		kill func(nc *nats.Conn, px *pausingProxy)
	}{
		{"caller_closes", func(nc *nats.Conn, _ *pausingProxy) { nc.Close() }},
		{"reconnects_exhausted", func(_ *nats.Conn, px *pausingProxy) { px.Close() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkLeaks := leakCheck(t)
			ns := startNATS(t, localOpts(-1))
			px := newPausingProxy(t, ns.Addr().String())
			closed := make(chan struct{})
			goNC, err := nats.Connect(px.URL(), nats.MaxReconnects(2), nats.ReconnectWait(10*time.Millisecond),
				nats.ReconnectJitter(0, 0), nats.ClosedHandler(func(*nats.Conn) { close(closed) }))
			if err != nil {
				t.Fatal(err)
			}
			srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
				HeartbeatTimeout: time.Minute,
				Config:           mt5.Config{PingInterval: time.Minute},
			})
			if err != nil {
				t.Fatal(err)
			}
			eaA, eaB := mt5test.NewNATS("a"), mt5test.NewNATS("b")
			eaA.Handlers["hold"] = func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }
			eaA.HeartbeatInterval, eaB.HeartbeatInterval = 20*time.Millisecond, 20*time.Millisecond
			if err := eaA.Connect(ns.ClientURL()); err != nil {
				t.Fatal(err)
			}
			termA := acceptNoCleanup(t, srv, 5*time.Second)
			if err := eaB.Connect(ns.ClientURL()); err != nil {
				t.Fatal(err)
			}
			termB := acceptNoCleanup(t, srv, 5*time.Second)
			if termA.Hello().Node != "a" || termB.Hello().Node != "b" {
				t.Fatalf("accepted %s and %s, want nodes a and b", termA.RemoteAddr(), termB.RemoteAddr())
			}

			held := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				held <- termA.Call(ctx, "hold", nil, nil)
			}()
			eventually(t, 5*time.Second, func() bool { return len(eaA.Requests()) > 0 }, func() string { return "hold request never reached the EA" })

			tc.kill(goNC, px)
			waitFor(t, closed, 10*time.Second, "Go connection closed for good")

			select {
			case err := <-held:
				if !errors.Is(err, mt5.ErrClosed) {
					t.Fatalf("in-flight call: err = %v, want ErrClosed", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight call still running 5s after the connection closed")
			}
			waitDone(t, termA, 5*time.Second)

			pingErr := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				_, err := termB.Ping(ctx)
				pingErr <- err
			}()
			select {
			case err := <-pingErr:
				if !errors.Is(err, mt5.ErrClosed) {
					t.Fatalf("new call after the connection closed: err = %v, want ErrClosed", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("new call still running 5s after the connection closed")
			}
			waitDone(t, termB, 5*time.Second)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, err = srv.Accept(ctx)
			cancel()
			if !errors.Is(err, mt5.ErrServerClosed) || !errors.Is(err, nats.ErrConnectionClosed) {
				t.Fatalf("Accept after the connection closed: err = %v, want ErrServerClosed and nats.ErrConnectionClosed", err)
			}

			within(t, 5*time.Second, "Server.Close after the connection closed", func() {
				if err := srv.Close(); err != nil {
					t.Errorf("Server.Close: %v", err)
				}
			})
			eaA.Close()
			eaB.Close()
			px.Close()
			stopNATS(ns)
			checkLeaks()
		})
	}
}

// When the Go side's *nats.Conn closes for good, the Server shuts down: an
// Accept that is waiting returns an error matching mt5.ErrServerClosed and
// nats.ErrConnectionClosed (a supervisor loop learns that it must reconnect),
// later Accepts return the same, and a Terminal with no call in flight closes
// with ErrClosed at once instead of at HeartbeatTimeout or the next ping (both
// set to a minute here). The Server watches nc through its own
// StatusChanged(nats.CLOSED) listener, not the caller's ClosedHandler.
func TestAcceptReturnsWhenConnCloses(t *testing.T) {
	url := runNATS(t, 0)
	goNC, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
		HeartbeatTimeout: time.Minute,
		Config:           mt5.Config{PingInterval: time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 20 * time.Millisecond
	connectEA(t, url, ea)
	term := acceptNoCleanup(t, srv, 5*time.Second)
	t.Cleanup(func() { term.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	acceptErr := make(chan error, 1)
	go func() {
		extra, err := srv.Accept(ctx)
		if err == nil {
			err = fmt.Errorf("Accept returned a Terminal %s", extra.RemoteAddr())
		}
		acceptErr <- err
	}()
	goNC.Close()
	select {
	case err := <-acceptErr:
		if errors.Is(err, context.DeadlineExceeded) || strings.HasPrefix(err.Error(), "Accept returned") {
			t.Fatalf("Accept after the connection closed: %v", err)
		}
		if !errors.Is(err, mt5.ErrServerClosed) || !errors.Is(err, nats.ErrConnectionClosed) {
			t.Fatalf("Accept after the connection closed: err = %v, want ErrServerClosed and nats.ErrConnectionClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept still waiting 5s after the Go connection closed for good")
	}
	waitDone(t, term, 5*time.Second)
	if !errors.Is(term.Err(), mt5.ErrClosed) {
		t.Fatalf("idle Terminal after the connection closed: Err = %v, want ErrClosed", term.Err())
	}
	if _, err := srv.Accept(context.Background()); !errors.Is(err, mt5.ErrServerClosed) || !errors.Is(err, nats.ErrConnectionClosed) {
		t.Fatalf("second Accept after the connection closed: err = %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Server.Close after the connection closed: %v", err)
	}
}

// closedListeners returns how many status listeners nc holds for
// nats.CLOSED. nats.go has no API for this, so it reads the unexported field
// Conn.statListeners (map[Status]map[chan Status]struct{} in nats.go v1.56.0)
// by reflection, read-only and without nc.mu: call it only while no other
// goroutine registers or removes a listener on nc. If a nats.go upgrade
// renames or retypes the field, the test fails here instead of passing
// without checking.
func closedListeners(t *testing.T, nc *nats.Conn) int {
	t.Helper()
	f := reflect.ValueOf(nc).Elem().FieldByName("statListeners")
	if !f.IsValid() || f.Kind() != reflect.Map || f.Type().Key() != reflect.TypeOf(nats.CLOSED) {
		t.Fatal("nats.Conn has no statListeners map keyed by nats.Status; nats.go changed, update closedListeners")
	}
	m := f.MapIndex(reflect.ValueOf(nats.CLOSED))
	if !m.IsValid() {
		return 0
	}
	if m.Kind() != reflect.Map {
		t.Fatalf("nats.Conn.statListeners[CLOSED] is a %s, want a map; update closedListeners", m.Kind())
	}
	return m.Len()
}

// Server.Close removes the Server's status listener from nc and stops the
// goroutine that reads it, while nc stays open (the caller owns it). A
// listener left behind would keep the goroutine, and the Server, alive for
// as long as nc lives; a channel closed without RemoveStatusListener ends the
// goroutine but stays in nc's listener map, one stale entry per Server made
// on a long-lived nc. leakCheck catches the first, the listener count the
// second.
func TestServerCloseStopsWatchingConn(t *testing.T) {
	url := runNATS(t, 0)
	goNC, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	checkLeaks := leakCheck(t)
	n0 := closedListeners(t, goNC)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if n := closedListeners(t, goNC); n != n0+1 {
		t.Fatalf("CLOSED listeners %d -> %d after NewServer, want one more", n0, n)
	}
	within(t, 5*time.Second, "Server.Close with the status listener registered", func() {
		if err := srv.Close(); err != nil {
			t.Errorf("Server.Close: %v", err)
		}
	})
	checkLeaks()
	if n := closedListeners(t, goNC); n != n0 {
		t.Fatalf("CLOSED listeners %d -> %d after Server.Close, want the listener removed", n0, n)
	}
	if goNC.IsClosed() {
		t.Fatal("Server.Close closed the caller's *nats.Conn")
	}
	if _, err := srv.Accept(context.Background()); err != mt5.ErrServerClosed {
		t.Fatalf("Accept after Close: err = %v, want exactly mt5.ErrServerClosed", err)
	}
}

// A NewServer that fails leaves no status listener on the caller's nc: the
// caller keeps nc, so a listener left behind would stay registered for nc's
// lifetime with no Server to read it. A closed nc makes the first Subscribe
// fail (TestSubscribePermissionDenied covers the later error paths).
func TestNewServerFailureRemovesStatusListener(t *testing.T) {
	url := runNATS(t, 0)
	goNC, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	goNC.Close()
	n0 := closedListeners(t, goNC)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{})
	if err == nil {
		srv.Close()
		t.Fatal("NewServer on a closed *nats.Conn succeeded")
	}
	if !errors.Is(err, nats.ErrConnectionClosed) {
		t.Fatalf("NewServer on a closed *nats.Conn: err = %v, want nats.ErrConnectionClosed", err)
	}
	if n := closedListeners(t, goNC); n != n0 {
		t.Fatalf("CLOSED listeners %d -> %d after a failed NewServer, want unchanged", n0, n)
	}
}
