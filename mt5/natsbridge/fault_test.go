package natsbridge_test

// Fault tests for the NATS transport: a NATS server restart in the middle of
// a session, a tick flood nobody reads, payloads over the server's
// max_payload, malformed and duplicate hellos, subject permission violations
// with the shipped docker/nats/nats.conf, discover racing hellos, and many
// concurrent calls with mixed deadlines.
//
// Synchronisation is by channels, NATS flushes and bounded condition waits;
// no test sleeps to let something happen.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"slices"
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

// localOpts is an embedded nats-server on 127.0.0.1:port (-1 = random port).
func localOpts(port int) *server.Options {
	return &server.Options{Host: "127.0.0.1", Port: port, NoLog: true, NoSigs: true}
}

// startNATS starts an embedded nats-server. The caller stops it (stopNATS),
// so a test can restart it on the same port.
func startNATS(t *testing.T, opts *server.Options) *server.Server {
	t.Helper()
	ns, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	return ns
}

func stopNATS(ns *server.Server) {
	ns.Shutdown()
	ns.WaitForShutdown()
}

// connEvents collects a nats.Conn's connection-state callbacks.
type connEvents struct {
	disconnected chan struct{}
	reconnected  chan struct{}
	errs         chan error // async errors (-ERR permissions violation, slow consumer)
}

func newConnEvents() *connEvents {
	return &connEvents{
		disconnected: make(chan struct{}, 16),
		reconnected:  make(chan struct{}, 16),
		errs:         make(chan error, 64),
	}
}

// options reconnects fast and forever and reports every state change.
func (e *connEvents) options(extra ...nats.Option) []nats.Option {
	return append([]nats.Option{
		nats.ReconnectWait(10 * time.Millisecond),
		nats.ReconnectJitter(0, 0),
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(*nats.Conn, error) { notify(e.disconnected) }),
		nats.ReconnectHandler(func(*nats.Conn) { notify(e.reconnected) }),
		nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
			select {
			case e.errs <- err:
			default:
			}
		}),
	}, extra...)
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func waitFor(t *testing.T, ch <-chan struct{}, within time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(within):
		t.Fatalf("%s: not within %v", what, within)
	}
}

// waitErr waits for an async connection error that matches.
func waitErr(t *testing.T, errs <-chan error, within time.Duration, match func(error) bool, what string) error {
	t.Helper()
	deadline := time.After(within)
	var seen []string
	for {
		select {
		case err := <-errs:
			if match(err) {
				return err
			}
			seen = append(seen, err.Error())
		case <-deadline:
			t.Fatalf("%s: no matching error within %v (seen %q)", what, within, seen)
		}
	}
}

// eventually waits until cond holds, polling it, or fails after within.
func eventually(t *testing.T, within time.Duration, cond func() bool, msg func() string) {
	t.Helper()
	deadline := time.NewTimer(within)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for !cond() {
		select {
		case <-deadline.C:
			t.Fatal(msg())
		case <-poll.C:
		}
	}
}

// within runs f and fails the test if it has not returned after d. f keeps
// running in the background in that case (it is stuck, which is the bug).
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: blocked for more than %v", what, d)
	}
}

// acceptNoCleanup accepts a Terminal without registering a Close: tests that
// check what the Server closes by itself use it.
func acceptNoCleanup(t *testing.T, srv *natsbridge.Server, d time.Duration) *mt5.Terminal {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	return term
}

// goroutineStacks returns the stacks of all goroutines but the caller's,
// keyed by goroutine id.
func goroutineStacks() map[string]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := make(map[string]string)
	for i, g := range strings.Split(string(buf), "\n\n") {
		if i == 0 {
			continue // "goroutine N [running]:" of the caller is always first
		}
		f := strings.Fields(g)
		if len(f) > 1 && f[0] == "goroutine" {
			out[f[1]] = g
		}
	}
	return out
}

// leakCheck records the goroutines that exist now. The returned func waits
// (bounded) until runtime.NumGoroutine is back to that count and no goroutine
// started since then is still running gomql5 or NATS code, and fails the test
// with the leaked stacks otherwise. Without new dependencies, it does what
// goleak.VerifyNone with IgnoreCurrent does.
func leakCheck(t *testing.T) func() {
	t.Helper()
	before := goroutineStacks()
	n0 := runtime.NumGoroutine()
	return func() {
		t.Helper()
		var leaked []string
		var n int
		cond := func() bool {
			leaked = leaked[:0]
			for id, g := range goroutineStacks() {
				if _, ok := before[id]; ok {
					continue
				}
				if strings.Contains(g, "github.com/condrove10/gomql5/") || strings.Contains(g, "github.com/nats-io/") {
					leaked = append(leaked, g)
				}
			}
			n = runtime.NumGoroutine()
			return len(leaked) == 0 && n <= n0
		}
		eventually(t, 10*time.Second, cond, func() string {
			return fmt.Sprintf("goroutine leak: NumGoroutine %d -> %d, %d new goroutines in gomql5/NATS code:\n\n%s",
				n0, n, len(leaked), strings.Join(leaked, "\n\n"))
		})
	}
}

func helloBytes(t *testing.T, h protocol.Hello) []byte {
	t.Helper()
	h.Token = ""
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func okHandler(map[string]any) (any, *protocol.Error) { return true, nil }

// waitHellos waits (bounded) until a separate connection to url has seen n
// hellos of session after this call. With the EA's heartbeat at interval,
// that is at least (n-1) x interval of real time, measured by the EA's own
// heartbeat instead of a sleep.
func waitHellos(t *testing.T, url, session string, n int, within time.Duration) {
	t.Helper()
	nc, err := nats.Connect(url, nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	var seen atomic.Int64
	if _, err := nc.Subscribe(natsbridge.HelloWildcard, func(m *nats.Msg) {
		var h protocol.Hello
		if json.Unmarshal(m.Data, &h) == nil && h.Session == session {
			seen.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	eventually(t, within, func() bool { return seen.Load() >= int64(n) }, func() string {
		return fmt.Sprintf("saw %d hellos of session %s, want %d", seen.Load(), session, n)
	})
}

// ------------------------------------------------ NATS server restart

// The NATS server restarts while a session is up, and the EA keeps its
// session (its NATS connection reconnects underneath it). The Go client
// reconnects, the same Terminal serves calls and events again, an in-flight
// call ends at its own deadline, and nothing leaks once everything is closed.
func TestNATSRestartSameSessionRecovers(t *testing.T) {
	checkLeaks := leakCheck(t)

	ns := startNATS(t, localOpts(-1))
	port := ns.Addr().(*net.TCPAddr).Port
	url := ns.ClientURL()

	goEv, eaEv := newConnEvents(), newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
	if err != nil {
		t.Fatal(err)
	}
	// The outage is shorter than both the heartbeat timeout and the ping
	// interval, set here explicitly so the test does not depend on defaults.
	// An outage longer than PingInterval is TestNATSOutageLongerThanPingInterval.
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
		HeartbeatTimeout: time.Minute,
		Config:           mt5.Config{PingInterval: time.Minute},
	})
	if err != nil {
		t.Fatal(err)
	}
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 20 * time.Millisecond
	ea.Handlers[mt5.MethodSubscribeTicks] = okHandler
	ea.Handlers["hold"] = func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }
	if err := ea.Connect(url, eaEv.options()...); err != nil {
		t.Fatal(err)
	}
	term := acceptNoCleanup(t, srv, 5*time.Second)
	if err := term.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
		t.Fatal(err)
	}

	// A call in flight when the server goes away ends at its own deadline.
	held := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		held <- term.Call(ctx, "hold", nil, nil)
	}()
	eventually(t, 5*time.Second, func() bool {
		return slices.ContainsFunc(ea.Requests(), func(r map[string]any) bool { return r["method"] == "hold" })
	}, func() string { return "hold request never reached the EA" })

	stopNATS(ns)
	waitFor(t, goEv.disconnected, 5*time.Second, "Go client disconnect")
	waitFor(t, eaEv.disconnected, 5*time.Second, "EA disconnect")

	// During the outage a call fails at its deadline and does not close the
	// Terminal: a timeout is not "no responders", and neither the heartbeat
	// timeout nor a ping is due within this outage.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = term.Ping(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping during outage: err = %v, want DeadlineExceeded", err)
	}
	assertOpen(t, term)

	ns2 := startNATS(t, localOpts(port))
	waitFor(t, goEv.reconnected, 10*time.Second, "Go client reconnect")
	waitFor(t, eaEv.reconnected, 10*time.Second, "EA reconnect")
	// Both sides have re-sent their subscriptions; make sure ns2 has them.
	if err := goNC.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ea.Flush(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-held:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("in-flight call across the restart: err = %v, want DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call did not end at its deadline")
	}

	// The same Terminal works again: calls and events.
	if _, err := term.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after restart: %v", err)
	}
	if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": 42}); err != nil {
		t.Fatal(err)
	}
	select {
	case tk := <-term.Ticks():
		if tk.TimeMsc != 42 {
			t.Fatalf("tick %+v", tk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no tick after restart: event subscription not restored")
	}
	assertOpen(t, term)

	// The hello subscription is back too: an EA that appears now is accepted.
	ea2 := mt5test.NewNATS("n2")
	if err := ea2.Connect(url); err != nil {
		t.Fatal(err)
	}
	term2 := acceptNoCleanup(t, srv, 5*time.Second)
	if term2.Hello().Node != "n2" {
		t.Fatalf("accepted %+v, want node n2", term2.Hello())
	}
	if _, err := term2.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Teardown in order, then nothing may be left running.
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term, 5*time.Second)
	waitDone(t, term2, 5*time.Second)
	ea.Close()
	ea2.Close()
	goNC.Close()
	stopNATS(ns2)
	checkLeaks()
}

// An outage longer than PingInterval, with a heartbeat timeout far beyond
// it. A missed ping closes the Terminal (mt5.Config.PingInterval), and the
// lifecycle in docs/protocol.md names only ErrClosed closures for a NATS
// Terminal, so that close must match mt5.ErrClosed. pingLoop wraps the ping's
// own error (here the call deadline) under ErrClosed.
func TestNATSOutageLongerThanPingInterval(t *testing.T) {
	const ping = 50 * time.Millisecond
	ns := startNATS(t, localOpts(-1))
	url := ns.ClientURL()
	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{
		HeartbeatTimeout: time.Minute,
		Config:           mt5.Config{PingInterval: ping},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = 20 * time.Millisecond
	if err := ea.Connect(url, newConnEvents().options()...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })
	term := acceptNoCleanup(t, srv, 5*time.Second)
	t.Cleanup(func() { term.Close() })

	stopNATS(ns)
	waitFor(t, goEv.disconnected, 5*time.Second, "Go client disconnect")
	// Span several ping periods: each outage call ends at its own deadline,
	// one ping period long (or at once, with the close error, once closed).
	for range 6 {
		ctx, cancel := context.WithTimeout(context.Background(), ping)
		_, _ = term.Ping(ctx)
		cancel()
	}
	// pingLoop must have failed the Terminal by now; wait for it (bounded)
	// rather than poll, so the check cannot pass before the close happens.
	waitDone(t, term, 5*time.Second)
	if !errors.Is(term.Err(), mt5.ErrClosed) {
		t.Fatalf("Terminal closed during the outage with %v; the NATS lifecycle names only ErrClosed", term.Err())
	}
	if !errors.Is(term.Err(), context.DeadlineExceeded) {
		t.Fatalf("heartbeat close %v does not wrap the ping error", term.Err())
	}
}

// The NATS server restarts and the EA comes back on a new NATS connection,
// which, like the real EA, has a new session. The old Terminal closes with
// ErrClosed, the new one is offered by Accept, the old Terminal's event
// subscription is gone, and Server.Close closes the new one.
func TestNATSRestartNewSessionReplacesOld(t *testing.T) {
	checkLeaks := leakCheck(t)

	ns := startNATS(t, localOpts(-1))
	port := ns.Addr().(*net.TCPAddr).Port
	url := ns.ClientURL()

	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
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
	ea1 := mt5test.NewNATS(node)
	if err := ea1.Connect(url, nats.NoReconnect()); err != nil {
		t.Fatal(err)
	}
	term1 := acceptNoCleanup(t, srv, 5*time.Second)
	if _, err := term1.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	subsBefore := goNC.NumSubscriptions() // hello, bye, inbox, node events

	stopNATS(ns)
	waitFor(t, goEv.disconnected, 5*time.Second, "Go client disconnect")
	ns2 := startNATS(t, localOpts(port))
	waitFor(t, goEv.reconnected, 10*time.Second, "Go client reconnect")
	if err := goNC.Flush(); err != nil {
		t.Fatal(err)
	}

	ea2 := mt5test.NewNATS(node) // same node, new session
	if err := ea2.Connect(url); err != nil {
		t.Fatal(err)
	}
	term2 := acceptNoCleanup(t, srv, 5*time.Second)
	if got := term2.Hello().Session; got != ea2.Hello.Session {
		t.Fatalf("accepted session %s, want the new %s", got, ea2.Hello.Session)
	}
	// The contract orders it: the old Terminal is closed first, then the new
	// one is offered. So it must already be closed when Accept returns.
	select {
	case <-term1.Done():
	default:
		t.Fatal("new session offered by Accept while the replaced Terminal is still open")
	}
	waitDone(t, term1, 5*time.Second)
	if _, err := term1.Ping(context.Background()); !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("Ping on replaced Terminal: %v, want ErrClosed", err)
	}
	if _, err := term2.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := goNC.NumSubscriptions(); n != subsBefore {
		t.Fatalf("Go connection has %d subscriptions, want %d: the replaced Terminal's event subscription leaked", n, subsBefore)
	}

	// Server.Close closes term2 (no explicit term2.Close here).
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term2, 5*time.Second)
	ea1.Close()
	ea2.Close()
	goNC.Close()
	stopNATS(ns2)
	checkLeaks()
}

// The NATS server restarts and the EA never comes back: the Terminal closes
// with ErrClosed when its heartbeats have stopped for HeartbeatTimeout.
func TestNATSRestartEAGoneClosesTerminal(t *testing.T) {
	checkLeaks := leakCheck(t)

	ns := startNATS(t, localOpts(-1))
	port := ns.Addr().(*net.TCPAddr).Port
	url := ns.ClientURL()

	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
	if err != nil {
		t.Fatal(err)
	}
	const hbTimeout, hbInterval = 300 * time.Millisecond, 50 * time.Millisecond
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{HeartbeatTimeout: hbTimeout})
	if err != nil {
		t.Fatal(err)
	}
	ea := mt5test.NewNATS(node)
	ea.HeartbeatInterval = hbInterval
	if err := ea.Connect(url, nats.NoReconnect()); err != nil {
		t.Fatal(err)
	}
	term := acceptNoCleanup(t, srv, 5*time.Second)

	// While the EA lives, its hellos keep the Terminal open for more than
	// twice the heartbeat timeout, so the close below is caused by the EA
	// going away, not by the Terminal's age.
	waitHellos(t, url, ea.Hello.Session, int(2*hbTimeout/hbInterval)+1, 5*time.Second)
	assertOpen(t, term)

	stopNATS(ns)
	waitFor(t, goEv.disconnected, 5*time.Second, "Go client disconnect")
	ns2 := startNATS(t, localOpts(port))
	waitFor(t, goEv.reconnected, 10*time.Second, "Go client reconnect")

	waitDone(t, term, 5*time.Second)
	if _, err := term.Ping(context.Background()); !errors.Is(err, mt5.ErrClosed) {
		t.Fatalf("Ping after heartbeat timeout: %v, want ErrClosed", err)
	}

	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	ea.Close()
	goNC.Close()
	stopNATS(ns2)
	checkLeaks()
}

// ------------------------------------------------ slow consumer / tick flood

// Nobody reads Ticks() while the EA floods ticks: the buffer fills, every
// further tick is dropped and counted, calls keep working during the flood,
// and Close does not block and closes Ticks().
//
// This is not a NATS slow-consumer test. nats.go allows 500k pending
// messages or 64 MiB per subscription by default, natsbridge exposes no
// pending limits, and 5000 ticks stay far below both even with a blocked
// callback. The Pings run on the inbox subscription's own goroutine, so they
// succeed even if the event path blocks; DroppedTicks is what catches that.
func TestTickFloodDropsWithoutDeadlock(t *testing.T) {
	const buffer, n = 8, 5000
	url := runNATS(t, 0)
	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{Config: mt5.Config{TickBuffer: buffer}})
	if err != nil {
		t.Fatal(err)
	}
	ea := mt5test.NewNATS(node)
	connectEA(t, url, ea)
	term := acceptNoCleanup(t, srv, 5*time.Second)
	// Bounded closes: a deadlocked event path must fail the test, not hang it.
	t.Cleanup(func() {
		within(t, 5*time.Second, "Server.Close", func() { srv.Close() })
	})

	var wg sync.WaitGroup
	errs := make(chan error, n)
	wg.Go(func() {
		for i := range n {
			if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": i}); err != nil {
				errs <- err
				return
			}
		}
		if err := ea.Flush(); err != nil {
			errs <- err
		}
	})
	for range 20 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := term.Ping(ctx); err != nil {
				errs <- fmt.Errorf("Ping during tick flood: %w", err)
			}
		})
	}
	within(t, 20*time.Second, "tick flood and concurrent calls", wg.Wait)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	eventually(t, 10*time.Second, func() bool { return term.DroppedTicks() == n-buffer }, func() string {
		return fmt.Sprintf("DroppedTicks = %d, want %d (buffer %d holds %d)", term.DroppedTicks(), n-buffer, buffer, len(term.Ticks()))
	})
	if _, err := term.Ping(context.Background()); err != nil {
		t.Fatalf("Ping after flood: %v", err)
	}

	within(t, 5*time.Second, "Terminal.Close with a full tick buffer", func() { term.Close() })
	// Ticks() must be closed with the Terminal; a missing close must fail
	// here, not hang the package until go test's -timeout.
	var drained []int64
	within(t, 5*time.Second, "drain Ticks() after Close", func() {
		for tk := range term.Ticks() {
			drained = append(drained, tk.TimeMsc)
		}
	})
	got := drained // within returned, so the drain is over
	if want := []int64{0, 1, 2, 3, 4, 5, 6, 7}; !slices.Equal(got, want) {
		t.Fatalf("buffered ticks %v, want the first %d %v", got, buffer, want)
	}
}

// ------------------------------------------------ max_payload

// With nats-server's default max_payload (1 MB): a request that is too large
// fails at once with nats.ErrMaxPayload; a response that is too large is
// replaced by the EA's "response too large" error, so the call fails at once;
// and in every case the Terminal and both NATS connections stay usable.
//
// /request is mostly nats.go's client-side size check (natsbridge must pass
// the error through without closing the Terminal); /response checks the EA's
// fallback as mirrored by NATSFakeEA. /event exercises no natsbridge code: the
// EA's client refuses the publish (nats.go here, Nats.mqh Publish in the real
// EA) before anything reaches the server. It documents that an oversized
// event is lost without harm, and that the next event still arrives.
func TestPayloadOverMaxPayload(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	url := runNATS(t, 0)
	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := mt5test.NewNATS(node)
	ea.Handlers["echo_len"] = func(p map[string]any) (any, *protocol.Error) { s, _ := p["s"].(string); return len(s), nil }
	ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return big, nil }
	connectEA(t, url, ea)
	term := accept(t, srv)

	stillUsable := func(t *testing.T) {
		t.Helper()
		assertOpen(t, term)
		if !goNC.IsConnected() {
			t.Fatalf("Go connection status %v", goNC.Status())
		}
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatalf("Ping after oversized payload: %v", err)
		}
	}

	t.Run("request", func(t *testing.T) {
		before := len(ea.Requests())
		start := time.Now()
		err := term.Call(context.Background(), "echo_len", map[string]any{"s": big}, nil)
		if !errors.Is(err, nats.ErrMaxPayload) {
			t.Fatalf("err = %v, want nats.ErrMaxPayload", err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("oversized request failed after %v, want at once", d)
		}
		stillUsable(t)
		if got := len(ea.Requests()) - before; got != 1 { // only the Ping arrived
			t.Fatalf("EA received %d requests, want only the Ping", got)
		}
	})
	t.Run("response", func(t *testing.T) {
		// The deadline is far away (and below the 6 s default heartbeat
		// timeout of this EA without heartbeats): the error must come from
		// the EA, not from the timeout.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		start := time.Now()
		err := term.Call(ctx, "big", nil, nil)
		var perr *protocol.Error
		if !errors.As(err, &perr) || perr.Code != protocol.ErrCodeFail || !strings.Contains(perr.Message, "response too large") {
			t.Fatalf("err = %v, want *protocol.Error code %d \"response too large: ...\" (GoBridge.mq5 NatsRpc)", err, protocol.ErrCodeFail)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("oversized response failed after %v, want at once", d)
		}
		stillUsable(t)
	})
	t.Run("event", func(t *testing.T) {
		ev, _ := json.Marshal(protocol.Envelope{Type: protocol.TypeEvent, Event: "tick", Data: json.RawMessage(`{"symbol":"` + big + `"}`)})
		if err := ea.SendRaw("tick", ev); !errors.Is(err, nats.ErrMaxPayload) {
			t.Fatalf("oversized event: err = %v, want nats.ErrMaxPayload", err)
		}
		if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": 7}); err != nil {
			t.Fatal(err)
		}
		select {
		case tk, ok := <-term.Ticks():
			if !ok {
				t.Fatalf("Ticks() closed: %v", term.Err())
			}
			if tk.Symbol != "EURUSD" || tk.TimeMsc != 7 {
				t.Fatalf("tick %+v", tk)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no tick after the oversized event")
		}
		stillUsable(t)
	})
	select {
	case err := <-goEv.errs:
		t.Fatalf("async error on the Go connection: %v", err)
	default:
	}
}

// ------------------------------------------------ malformed hello

// Malformed hellos and byes are ignored: no hello becomes a Terminal, no bye
// closes one, nothing panics, and the Server keeps accepting valid hellos.
// All hellos come from one connection, so the valid hello published last is
// processed last: if Accept returns anything else first, a malformed hello
// got through.
func TestMalformedHelloIgnored(t *testing.T) {
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{})
	raw := dial(t, url)

	base := mt5test.NewNATS("good").Hello
	// Each malformed hello names its own node (unless the defect is the node
	// itself), so a later hello can never replace, and so hide, a Terminal it
	// wrongly created.
	var nodes int
	hello := func(mut func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(helloBytes(t, base), &m); err != nil {
			t.Fatal(err)
		}
		nodes++
		m["node"] = fmt.Sprintf("bad%d", nodes)
		mut(m)
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	set := func(k string, v any) func(map[string]any) { return func(m map[string]any) { m[k] = v } }
	del := func(k string) func(map[string]any) { return func(m map[string]any) { delete(m, k) } }

	bad := []struct {
		name string
		b    []byte
	}{
		{"empty", nil},
		{"not json", []byte("hello")},
		{"truncated", hello(func(map[string]any) {})[:20]},
		{"null", []byte("null")},
		{"array", []byte(`[{"type":"hello"}]`)},
		{"string", []byte(`"hello"`)},
		{"number", []byte("42")},
		{"proto as string", hello(set("proto", "1"))},
		{"node as number", hello(set("node", 7))},
		{"missing node", hello(del("node"))},
		{"empty node", hello(set("node", ""))},
		{"missing session", hello(del("session"))},
		{"empty session", hello(set("session", ""))},
		{"node with dot", hello(set("node", "a.b"))},
		{"node *", hello(set("node", "*"))},
		{"node >", hello(set("node", ">"))},
		{"node with space", hello(set("node", "a b"))},
		{"node with NUL", hello(set("node", "a\x00b"))},
		{"node not ASCII", hello(set("node", "nöde"))},
		{"wrong type", hello(set("type", protocol.TypeResponse))},
		{"wrong proto", hello(set("proto", protocol.Version+1))},
		{"heartbeat_ms as string", hello(set("heartbeat_ms", "2000"))},
		{"heartbeat_ms fractional", hello(set("heartbeat_ms", 2000.5))},
	}
	for _, c := range bad {
		// On its own node's subject when the node is a plain token, so the
		// subject-node check cannot drop it before its own defect is seen.
		subj := natsbridge.HelloSubject(base.Node)
		var m map[string]any
		if json.Unmarshal(c.b, &m) == nil {
			if n, ok := m["node"].(string); ok && n != "" && !strings.ContainsAny(n, ".*> \t\x00") {
				subj = natsbridge.HelloSubject(n)
			}
		}
		if err := raw.Publish(subj, c.b); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if err := raw.Publish(natsbridge.HelloSubject(base.Node), helloBytes(t, base)); err != nil {
		t.Fatal(err)
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}

	term := accept(t, srv)
	if h := term.Hello(); h.Node != "good" || h.Session != base.Session {
		t.Fatalf("malformed hello became a Terminal: %+v (want node good, session %s)", h, base.Session)
	}

	// Still accepting: the next valid hello is the next Terminal.
	next := base
	next.Node, next.Session = "good2", mt5test.NewSession()
	if err := raw.Publish(natsbridge.HelloSubject(next.Node), helloBytes(t, next)); err != nil {
		t.Fatal(err)
	}
	term2 := accept(t, srv)
	if h := term2.Hello(); h.Node != "good2" || h.Session != next.Session {
		t.Fatalf("accepted %+v, want node good2", h)
	}

	// Malformed and foreign byes while "good" is live: none may close it. A
	// bye without a session must not match every session, and a stale
	// session's bye must not close the node's current Terminal. The valid bye
	// for good2 goes last on the same connection and subject, so onBye has
	// handled every earlier bye once term2 is closed: a barrier, no sleep.
	for _, b := range []string{
		"", "{", "null", "[]", `{"node":1,"session":2}`,
		`{"node":"good"}`,
		`{"node":"good","session":""}`,
		`{"node":"good","session":"stale"}`,
		`{"session":"` + base.Session + `"}`,
		`{"node":"","session":"` + base.Session + `"}`,
	} {
		if err := raw.Publish(natsbridge.ByeSubject(base.Node), []byte(b)); err != nil {
			t.Fatal(err)
		}
	}
	bye, _ := json.Marshal(map[string]string{"node": next.Node, "session": next.Session})
	if err := raw.Publish(natsbridge.ByeSubject(next.Node), bye); err != nil {
		t.Fatal(err)
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term2, 5*time.Second)
	assertOpen(t, term)
}

// A hello or bye whose body names another node than its subject token is
// dropped and logged: the NATS server checks only the subject against the
// sender's user (one user per node), so the body cannot be trusted to name
// the sender. On a server without permissions: a hello for node b on node
// a's subject must not create (or replace) b's Terminal, and a bye for b's
// live session on a's subject must not close it. The valid hello and bye
// published after each forgery, on the same connection and subscription,
// are the barriers: once they took effect the forgery was handled.
func TestHelloByeSubjectNodeMismatchDropped(t *testing.T) {
	logs := &logSink{}
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1, Config: mt5.Config{Logger: slog.New(logs)}})
	b := mt5test.NewNATS("b")
	connectEA(t, url, b)
	bterm := accept(t, srv)

	raw := dial(t, url)
	forged := b.Hello
	forged.Session = mt5test.NewSession() // would replace b's Terminal
	if err := raw.Publish(natsbridge.HelloSubject("a"), helloBytes(t, forged)); err != nil {
		t.Fatal(err)
	}
	unknown := mt5test.NewNATS("c").Hello // would be a new Terminal for c
	if err := raw.Publish(natsbridge.HelloSubject("a"), helloBytes(t, unknown)); err != nil {
		t.Fatal(err)
	}
	a := mt5test.NewNATS("a").Hello
	if err := raw.Publish(natsbridge.HelloSubject("a"), helloBytes(t, a)); err != nil {
		t.Fatal(err)
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	aterm := accept(t, srv)
	if h := aterm.Hello(); h.Node != "a" || h.Session != a.Session {
		t.Fatalf("accepted %+v, want node a: a hello whose body names another node than its subject became a Terminal", h)
	}
	if n := logs.count("hello for another node than its subject", "subject=gomql5.hello.a"); n != 2 {
		t.Errorf("%d hello drops logged, want 2", n)
	}

	bye, _ := json.Marshal(map[string]string{"node": "b", "session": b.Hello.Session})
	if err := raw.Publish(natsbridge.ByeSubject("a"), bye); err != nil {
		t.Fatal(err)
	}
	abye, _ := json.Marshal(map[string]string{"node": "a", "session": a.Session})
	if err := raw.Publish(natsbridge.ByeSubject("a"), abye); err != nil {
		t.Fatal(err)
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, aterm, 5*time.Second)
	assertOpen(t, bterm)
	if _, err := bterm.Ping(context.Background()); err != nil {
		t.Fatalf("node b after a bye for it on node a's subject: %v", err)
	}
	if n := logs.count("bye for another node than its subject", "node=b", "subject=gomql5.bye.a"); n != 1 {
		t.Errorf("%d bye drops logged, want 1", n)
	}
}

// A hello with an empty session is refused even for a node whose last
// session said bye. The bye map then holds that session, so the guard that
// drops hellos of a session that said bye does not catch "", and only the
// empty-session check does. A marker hello from another node, published
// after it on the same connection, must be the next Terminal.
func TestEmptySessionHelloAfterByeIgnored(t *testing.T) {
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{})
	ea := mt5test.NewNATS("x1")
	connectEA(t, url, ea)
	term := accept(t, srv)
	if err := ea.Bye(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, term, 5*time.Second)

	raw := dial(t, url)
	empty := ea.Hello
	empty.Session = ""
	marker := mt5test.NewNATS("marker").Hello
	for _, h := range []protocol.Hello{empty, marker} {
		if err := raw.Publish(natsbridge.HelloSubject(h.Node), helloBytes(t, h)); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	if h := accept(t, srv).Hello(); h.Node != marker.Node || h.Session != marker.Session {
		t.Fatalf("empty-session hello became a Terminal: %+v (want node %s first)", h, marker.Node)
	}
}

// ------------------------------------------------ duplicate session hello

// Hellos repeating a known (node, session), from the EA itself or replayed
// on other connections, concurrently, never create a Terminal: only a new
// session does. A marker hello from another node, published after all the
// duplicates were flushed, must be the next Terminal.
func TestDuplicateSessionHelloNoNewTerminal(t *testing.T) {
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{})

	marker := func(t *testing.T, name string) {
		t.Helper()
		m := mt5test.NewNATS(name).Hello
		raw := dial(t, url)
		if err := raw.Publish(natsbridge.HelloSubject(m.Node), helloBytes(t, m)); err != nil {
			t.Fatal(err)
		}
		if err := raw.Flush(); err != nil {
			t.Fatal(err)
		}
		if h := accept(t, srv).Hello(); h.Node != name {
			t.Fatalf("a duplicate hello created a Terminal: accepted %+v before marker %s", h, name)
		}
	}
	// replay publishes hello `copies` times on each of `conns` new connections
	// at the same time and returns once every copy reached the server.
	replay := func(t *testing.T, h protocol.Hello, conns, copies int) {
		t.Helper()
		hello := helloBytes(t, h)
		var wg sync.WaitGroup
		errs := make(chan error, conns)
		for range conns {
			nc := dial(t, url)
			wg.Go(func() {
				for range copies {
					if err := nc.Publish(natsbridge.HelloSubject(h.Node), hello); err != nil {
						errs <- err
						return
					}
				}
				errs <- nc.Flush()
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("accepted session", func(t *testing.T) {
		ea := mt5test.NewNATS(node)
		connectEA(t, url, ea)
		term := accept(t, srv)
		for range 50 {
			if err := ea.PublishHello(); err != nil {
				t.Fatal(err)
			}
		}
		if err := ea.Flush(); err != nil {
			t.Fatal(err)
		}
		replay(t, ea.Hello, 8, 50)
		marker(t, "marker1")
		assertOpen(t, term)
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("new session flooded before Accept", func(t *testing.T) {
		h := mt5test.NewNATS("dup").Hello
		replay(t, h, 8, 50)
		term := accept(t, srv)
		if got := term.Hello(); got.Node != "dup" || got.Session != h.Session {
			t.Fatalf("accepted %+v, want node dup", got)
		}
		marker(t, "marker2")
		assertOpen(t, term)
	})
}

// ------------------------------------------------ discover racing hello

// EAs connect (each sending its connect hello and a heartbeat every 2 ms)
// while the Go side publishes discover in a loop, so connect hellos,
// heartbeats and discover replies of the same session cross each other.
// Every node must become exactly one Terminal, and all of them must stay
// open: a duplicate would replace (close) the first.
func TestDiscoverRacingHelloNoDuplicate(t *testing.T) {
	const nodes = 16
	url := runNATS(t, 0)
	goNC := dial(t, url)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	var discovers atomic.Int64
	stop, loopDone := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				loopDone <- nil
				return
			default:
			}
			if err := srv.Discover(); err != nil {
				loopDone <- err
				return
			}
			discovers.Add(1)
			if i%10 == 0 { // pace the loop by the server, not by a timer
				if err := goNC.Flush(); err != nil {
					loopDone <- err
					return
				}
			}
		}
	}()
	stopLoop := sync.OnceValue(func() error { close(stop); return <-loopDone })
	t.Cleanup(func() { stopLoop() })

	eas := make(map[string]*mt5test.NATSFakeEA, nodes)
	var wg sync.WaitGroup
	errs := make(chan error, nodes)
	for i := range nodes {
		ea := mt5test.NewNATS(fmt.Sprintf("n%02d", i))
		ea.HeartbeatInterval = 2 * time.Millisecond
		eas[ea.Hello.Node] = ea
		wg.Go(func() { errs <- ea.Connect(url) })
	}
	wg.Wait()
	close(errs)
	for _, ea := range eas {
		t.Cleanup(func() { ea.Close() })
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	terms := make(map[string]*mt5.Terminal, nodes)
	for len(terms) < nodes {
		term := accept(t, srv)
		h := term.Hello()
		if prev, dup := terms[h.Node]; dup {
			t.Fatalf("node %s accepted twice: sessions %s and %s", h.Node, prev.Hello().Session, h.Session)
		}
		ea := eas[h.Node]
		if ea == nil || h.Session != ea.Hello.Session {
			t.Fatalf("accepted unknown %+v", h)
		}
		terms[h.Node] = term
	}
	// Keep the race going for another 200 discovers.
	target := discovers.Load() + 200
	eventually(t, 20*time.Second, func() bool { return discovers.Load() >= target }, func() string {
		return fmt.Sprintf("discover loop stalled at %d", discovers.Load())
	})
	if err := stopLoop(); err != nil {
		t.Fatalf("Discover: %v", err)
	}

	// Deterministic tail: one more hello per EA, flushed, then a marker from a
	// new node. Any Terminal created by those duplicates comes before it.
	for _, ea := range eas {
		ea.StopHeartbeat()
		if err := ea.PublishHello(); err != nil {
			t.Fatal(err)
		}
		if err := ea.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	m := mt5test.NewNATS("marker").Hello
	if err := goNC.Publish(natsbridge.HelloSubject(m.Node), helloBytes(t, m)); err != nil {
		t.Fatal(err)
	}
	if h := accept(t, srv).Hello(); h.Node != "marker" {
		t.Fatalf("duplicate Terminal %+v accepted after the race", h)
	}
	for name, term := range terms {
		assertOpen(t, term)
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// ------------------------------------------------ concurrent calls

// 200 goroutines call at once with mixed deadlines: answered calls with long
// deadlines, answered calls with deadlines of 0-2 ms, calls the EA never
// answers, and calls whose reply subject receives another request's
// response (a misrouted reply). Then the EA answers the abandoned calls late
// while 100 more calls run. A call returns its own result or an error, never
// another call's result; abandoned calls end at their deadline; the Terminal
// stays open.
func TestConcurrentCallsMixedTimeoutsNoCrossTalk(t *testing.T) {
	ea := mt5test.NewNATS(node)
	ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["n"], nil }
	noReply := func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }
	ea.Handlers["hold"] = noReply
	ea.Handlers["misrouted"] = noReply
	url, _, term := setup(t, natsbridge.Config{}, ea)

	// A second subscriber on the rpc subject plays the misbehaving network:
	// it answers "misrouted" requests with a response for another id and
	// another result, and remembers "hold" requests to answer them late.
	type held struct {
		reply string
		id    uint64
		n     any
	}
	var mu sync.Mutex
	var holds []held
	sniffer := dial(t, url)
	if _, err := sniffer.Subscribe(natsbridge.RPCSubject(node), func(m *nats.Msg) {
		var req map[string]any
		if err := json.Unmarshal(m.Data, &req); err != nil {
			return
		}
		id := uint64(req["id"].(float64))
		switch req["method"] {
		case "hold":
			mu.Lock()
			holds = append(holds, held{m.Reply, id, req["n"]})
			mu.Unlock()
		case "misrouted":
			n := req["n"].(float64)
			b, _ := json.Marshal(map[string]any{"type": protocol.TypeResponse, "id": id + 1, "ok": true, "result": -1 - n})
			_ = m.Respond(b)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := sniffer.Flush(); err != nil {
		t.Fatal(err)
	}

	call := func(i int, method string, timeout time.Duration) (int, time.Duration, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		start := time.Now()
		n := -1
		err := term.Call(ctx, method, map[string]any{"n": i}, &n)
		return n, time.Since(start), err
	}

	const wave1, wave2 = 200, 100
	errs := make(chan error, wave1+wave2)
	var wg sync.WaitGroup
	for i := range wave1 {
		wg.Go(func() {
			switch i % 4 {
			case 0: // answered, long deadline: must succeed with its own result
				n, _, err := call(i, "echo", 10*time.Second)
				if err != nil || n != i {
					errs <- fmt.Errorf("echo %d: got %d, err %v", i, n, err)
				}
			case 1: // answered, deadline 0-1.8 ms: own result or DeadlineExceeded
				n, _, err := call(i, "echo", time.Duration(i%7)*300*time.Microsecond)
				switch {
				case err == nil && n != i:
					errs <- fmt.Errorf("cross-talk: short echo %d got %d", i, n)
				case err != nil && !errors.Is(err, context.DeadlineExceeded):
					errs <- fmt.Errorf("short echo %d: %v", i, err)
				}
			case 2: // never answered in time: DeadlineExceeded, at the deadline
				d := 20*time.Millisecond + time.Duration(i%5)*20*time.Millisecond
				n, took, err := call(i, "hold", d)
				if !errors.Is(err, context.DeadlineExceeded) {
					errs <- fmt.Errorf("hold %d: got %d, err %v, want DeadlineExceeded", i, n, err)
				} else if took > d+2*time.Second {
					errs <- fmt.Errorf("hold %d: returned after %v, deadline %v", i, took, d)
				}
			case 3: // answered with another request's response: an error, never that result
				n, _, err := call(i, "misrouted", 10*time.Second)
				if err == nil {
					errs <- fmt.Errorf("cross-talk: misrouted call %d returned %d", i, n)
				} else if !strings.Contains(err.Error(), "unexpected response") {
					errs <- fmt.Errorf("misrouted %d: %v", i, err)
				}
			}
		})
	}
	within(t, 30*time.Second, "first wave of calls", wg.Wait)

	// Late answers to the abandoned calls race a second wave of calls.
	mu.Lock()
	late := slices.Clone(holds)
	mu.Unlock()
	wg.Go(func() {
		for _, h := range late {
			b, _ := json.Marshal(map[string]any{"type": protocol.TypeResponse, "id": h.id, "ok": true, "result": h.n})
			if err := sniffer.Publish(h.reply, b); err != nil {
				errs <- err
				return
			}
		}
		if err := sniffer.Flush(); err != nil {
			errs <- err
		}
	})
	for i := wave1; i < wave1+wave2; i++ {
		wg.Go(func() {
			n, _, err := call(i, "echo", 10*time.Second)
			if err != nil || n != i {
				errs <- fmt.Errorf("second wave echo %d: got %d, err %v", i, n, err)
			}
		})
	}
	within(t, 30*time.Second, "second wave of calls", wg.Wait)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("%d abandoned calls answered late", len(late))

	assertOpen(t, term)
	if _, err := term.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	seen := map[float64]bool{}
	for _, r := range ea.Requests() {
		id := r["id"].(float64)
		if seen[id] {
			t.Fatalf("request id %v used twice", id)
		}
		seen[id] = true
	}
}

// ------------------------------------------------ permissions (nats.conf)

// The shipped docker/nats/nats.conf, loaded into an embedded server with the
// "go" user and one "ea-<node>" user per node (testConf, the users.conf
// tools/natsusers writes): the whole NATS transport works within the
// permissions, and each forbidden publish or subscribe is answered by the
// server with -ERR, reported to the connection's error handler as
// nats.ErrPermissionViolation, without closing the connection or the
// Terminals on it.
func TestPermissionsShippedConfig(t *testing.T) {
	opts := testConf(t, node, "n2", "n3")
	if opts.MaxPayload != 32<<20 {
		t.Fatalf("nats.conf max_payload = %d, want 32 MiB", opts.MaxPayload)
	}
	// A misconfigured Go user: the "go" permissions without _INBOX.>, so the
	// replies to its requests are forbidden.
	var goPerms *server.Permissions
	for _, u := range opts.Users {
		if u.Username == "go" {
			goPerms = u.Permissions
		}
	}
	if goPerms == nil || goPerms.Subscribe == nil {
		t.Fatalf("nats.conf has no subscribe permissions for user go")
	}
	noInbox := &server.Permissions{
		Publish: goPerms.Publish,
		Subscribe: &server.SubjectPermission{Allow: slices.DeleteFunc(slices.Clone(goPerms.Subscribe.Allow),
			func(s string) bool { return s == "_INBOX.>" })},
	}
	opts.Users = append(opts.Users, &server.User{Username: "go-noinbox", Password: goPass, Permissions: noInbox})
	opts.Host, opts.Port = "127.0.0.1", -1
	opts.Websocket.Host, opts.Websocket.Port = "127.0.0.1", -1
	opts.NoLog, opts.NoSigs = true, true
	ns := startNATS(t, opts)
	t.Cleanup(func() { stopNATS(ns) })
	url := ns.ClientURL()

	goEv := newConnEvents()
	goNC, err := nats.Connect(url, goEv.options(nats.UserInfo("go", goPass))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	// The EA sends no periodic hello here: liveness is not under test.
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{HeartbeatTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	big := strings.Repeat("x", 3<<20)
	ea := mt5test.NewNATS(node)
	ea.Handlers[mt5.MethodSubscribeTicks] = okHandler
	ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return big, nil }
	eaEv := newConnEvents()
	if err := ea.Connect(url, eaEv.options(nats.UserInfo(natsbridge.EAUser(node), eaPassFor(node)))...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })
	term := accept(t, srv)

	violation := func(op, subject string) func(error) bool {
		return func(err error) bool {
			return errors.Is(err, nats.ErrPermissionViolation) &&
				strings.Contains(strings.ToLower(err.Error()), strings.ToLower(op+` to "`+subject))
		}
	}

	t.Run("allowed flow", func(t *testing.T) {
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatalf("Ping (EA reply needs allow_responses): %v", err)
		}
		var got string
		if err := term.Call(context.Background(), "big", nil, &got); err != nil || len(got) != len(big) {
			t.Fatalf("3 MiB response: %d bytes, err %v", len(got), err)
		}
		if err := term.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
			t.Fatal(err)
		}
		if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": 1}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-term.Ticks():
		case <-time.After(5 * time.Second):
			t.Fatal("no tick: event subject not allowed end to end")
		}
		if err := srv.Discover(); err != nil {
			t.Fatal(err)
		}
		if err := goNC.Flush(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-goEv.errs:
			t.Fatalf("Go connection error in the allowed flow: %v", err)
		case err := <-eaEv.errs:
			t.Fatalf("EA connection error in the allowed flow: %v", err)
		default:
		}
	})

	t.Run("EA forbidden publish and subscribe", func(t *testing.T) {
		rawEv := newConnEvents()
		rawEA, err := nats.Connect(url, rawEv.options(nats.UserInfo(natsbridge.EAUser("n2"), eaPassFor("n2")))...)
		if err != nil {
			t.Fatal(err)
		}
		defer rawEA.Close()
		// An EA impersonating Go: a request to a node, a discover.
		if err := rawEA.Publish(natsbridge.RPCSubject(node), []byte(`{"id":1,"method":"order_send"}`)); err != nil {
			t.Fatal(err)
		}
		waitErr(t, rawEv.errs, 5*time.Second, violation("Publish", natsbridge.RPCSubject(node)), "EA publish to rpc")
		if err := rawEA.Publish(natsbridge.SubjectDiscover, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		waitErr(t, rawEv.errs, 5*time.Second, violation("Publish", natsbridge.SubjectDiscover), "EA publish discover")
		// An EA snooping other EAs' hellos and Go's replies.
		if _, err := rawEA.Subscribe(natsbridge.HelloWildcard, func(*nats.Msg) {}); err != nil {
			t.Fatal(err)
		}
		waitErr(t, rawEv.errs, 5*time.Second, violation("Subscription", natsbridge.HelloWildcard), "EA subscribe hello")
		if _, err := rawEA.Subscribe("_INBOX.>", func(*nats.Msg) {}); err != nil {
			t.Fatal(err)
		}
		waitErr(t, rawEv.errs, 5*time.Second, violation("Subscription", "_INBOX.>"), "EA subscribe _INBOX.>")

		// The connection survives: its next allowed hello is accepted.
		h := mt5test.NewNATS("n2").Hello
		if err := rawEA.Publish(natsbridge.HelloSubject(h.Node), helloBytes(t, h)); err != nil {
			t.Fatal(err)
		}
		if got := accept(t, srv).Hello(); got.Node != "n2" {
			t.Fatalf("accepted %+v, want n2", got)
		}
		assertOpen(t, term)
	})

	t.Run("Go forbidden publish", func(t *testing.T) {
		// Go forging an EA hello: rejected by the server, so the Server's own
		// subscription never sees it. Had it been allowed it would have
		// reached goNC before the flush returned, ahead of the marker.
		forged := mt5test.NewNATS("forged").Hello
		if err := goNC.Publish(natsbridge.HelloSubject(forged.Node), helloBytes(t, forged)); err != nil {
			t.Fatal(err)
		}
		if err := goNC.Flush(); err != nil {
			t.Fatal(err)
		}
		waitErr(t, goEv.errs, 5*time.Second, violation("Publish", natsbridge.HelloSubject(forged.Node)), "Go publish hello")
		// Go forging the EA's bye and events: also refused. Either would close
		// or fake the live Terminal.
		bye, _ := json.Marshal(map[string]string{"node": node, "session": ea.Hello.Session})
		if err := goNC.Publish(natsbridge.ByeSubject(node), bye); err != nil {
			t.Fatal(err)
		}
		waitErr(t, goEv.errs, 5*time.Second, violation("Publish", natsbridge.ByeSubject(node)), "Go publish bye")
		evt := "gomql5." + node + ".evt.tick"
		if err := goNC.Publish(evt, []byte(`{"type":"event","event":"tick","data":{"symbol":"EURUSD"}}`)); err != nil {
			t.Fatal(err)
		}
		waitErr(t, goEv.errs, 5*time.Second, violation("Publish", evt), "Go publish event")
		assertOpen(t, term)
		rawEA, err := nats.Connect(url, nats.UserInfo(natsbridge.EAUser("n3"), eaPassFor("n3")))
		if err != nil {
			t.Fatal(err)
		}
		defer rawEA.Close()
		if err := rawEA.Publish(natsbridge.HelloSubject("n3"), helloBytes(t, mt5test.NewNATS("n3").Hello)); err != nil {
			t.Fatal(err)
		}
		if got := accept(t, srv).Hello(); got.Node != "n3" {
			t.Fatalf("accepted %+v, want n3 (the forged hello must not exist)", got)
		}
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatalf("Ping after the violation: %v", err)
		}
	})

	t.Run("Go user without reply subjects", func(t *testing.T) {
		ev := newConnEvents()
		nc, err := nats.Connect(url, ev.options(nats.UserInfo("go-noinbox", goPass))...)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		srv2, err := natsbridge.NewServer(nc, natsbridge.Config{HeartbeatTimeout: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer srv2.Close()
		term2 := accept(t, srv2) // the running EA answers discover
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := term2.Ping(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Ping without reply permission: err = %v, want DeadlineExceeded", err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("Ping returned after %v", d)
		}
		waitErr(t, ev.errs, 5*time.Second, violation("Subscription", "_INBOX."), "Go subscribe _INBOX")
		assertOpen(t, term2)
		if !nc.IsConnected() {
			t.Fatalf("connection status %v", nc.Status())
		}
	})

	t.Run("bye", func(t *testing.T) {
		if err := ea.Bye(); err != nil {
			t.Fatal(err)
		}
		waitDone(t, term, 5*time.Second)
	})
}

// A Go user whose subscriptions the NATS server refuses: NewServer fails when
// it may not subscribe to gomql5.hello.* (instead of returning a Server whose
// Accept can only time out), and a node whose event subject is refused is
// never offered by Accept (its Terminal would receive no events).
func TestSubscribePermissionDenied(t *testing.T) {
	pub := &server.SubjectPermission{Allow: []string{natsbridge.SubjectDiscover, "gomql5.*.rpc"}}
	perms := func(sub ...string) *server.Permissions {
		return &server.Permissions{Publish: pub, Subscribe: &server.SubjectPermission{Allow: sub}}
	}
	opts := localOpts(-1)
	opts.Users = []*server.User{
		{Username: "ea", Password: "ea"},
		{Username: "nohello", Password: "go", Permissions: perms(natsbridge.ByeWildcard, "_INBOX.>", "gomql5.*.evt.>")},
		{Username: "nobye", Password: "go", Permissions: perms(natsbridge.HelloWildcard, "_INBOX.>", "gomql5.*.evt.>")},
		{Username: "okevt", Password: "go", Permissions: perms(natsbridge.HelloWildcard, natsbridge.ByeWildcard, "_INBOX.>", "gomql5.ok.evt.>")},
	}
	ns := startNATS(t, opts)
	t.Cleanup(func() { stopNATS(ns) })
	url := ns.ClientURL()
	conn := func(user, pass string) *nats.Conn {
		nc, err := nats.Connect(url, newConnEvents().options(nats.UserInfo(user, pass))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		return nc
	}

	for user, subj := range map[string]string{"nohello": natsbridge.HelloWildcard, "nobye": natsbridge.ByeWildcard} {
		nc := conn(user, "go")
		n0 := closedListeners(t, nc)
		srv, err := natsbridge.NewServer(nc, natsbridge.Config{})
		if err == nil {
			srv.Close()
			t.Fatalf("%s: NewServer succeeded although the subscription to %s is refused", user, subj)
		}
		// The wrapper names the refused subject: with hello allowed and bye
		// refused, the bye refusal must not be reported against hello
		// (subDenied matches the error to its own subject).
		if !errors.Is(err, nats.ErrPermissionViolation) || !strings.Contains(err.Error(), `"`+subj+`"`) ||
			!strings.HasPrefix(err.Error(), "natsbridge: subscribe "+subj+": ") {
			t.Fatalf("%s: NewServer err = %v, want \"natsbridge: subscribe %s: \" and nats.ErrPermissionViolation for %q", user, err, subj, subj)
		}
		// The failed NewServer leaves no status listener on the caller's nc.
		if n := closedListeners(t, nc); n != n0 {
			t.Fatalf("%s: CLOSED listeners %d -> %d after a failed NewServer, want unchanged", user, n0, n)
		}
	}

	okNC := conn("okevt", "go")
	srv, err := natsbridge.NewServer(okNC, natsbridge.Config{HeartbeatTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	// From one connection: the refused node first, then the allowed one. The
	// hellos are handled in order, so the allowed node must come first.
	raw := conn("ea", "ea")
	for _, n := range []string{"denied", "ok"} {
		if err := raw.Publish(natsbridge.HelloSubject(n), helloBytes(t, mt5test.NewNATS(n).Hello)); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	if h := accept(t, srv).Hello(); h.Node != "ok" {
		t.Fatalf("accepted node %s, want ok: a Terminal whose events are refused was offered", h.Node)
	}
	// The refused node's Terminal is closed (package doc), which releases its
	// event subscription: left are hello, bye and node ok's events.
	if n := okNC.NumSubscriptions(); n != 3 {
		t.Fatalf("Go connection has %d subscriptions, want 3: the refused node's Terminal was left open", n)
	}
}

// A node whose session is replaced before anyone calls Accept: Accept skips
// the replaced (closed) Terminal and offers the current session first. A
// wrong-type hello published last is the barrier: onHello runs serially, so
// once its warning is logged both earlier hellos have been handled.
func TestAcceptSkipsTerminalReplacedInQueue(t *testing.T) {
	logs := &logSink{}
	url := runNATS(t, 0)
	srv := newServer(t, url, natsbridge.Config{HeartbeatTimeout: -1, Config: mt5.Config{Logger: slog.New(logs)}})
	raw := dial(t, url)
	h1 := mt5test.NewNATS("q").Hello
	h2 := h1
	h2.Session = mt5test.NewSession()
	barrier := h1
	barrier.Type = protocol.TypeResponse
	for _, h := range []protocol.Hello{h1, h2, barrier} {
		if err := raw.Publish(natsbridge.HelloSubject(h.Node), helloBytes(t, h)); err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Flush(); err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, func() bool { return logs.count("hello with wrong type") == 1 },
		func() string { return "barrier hello not handled" })
	term := accept(t, srv)
	if got := term.Hello().Session; got != h2.Session {
		t.Fatalf("Accept offered session %s (Err %v), want the current session %s", got, term.Err(), h2.Session)
	}
	assertOpen(t, term)
}

// A node refused once is offered after the permission is granted (server
// config reload): the stale refusal recorded as the connection's LastError
// must not refuse the next subscription to the same subject.
func TestSubscribePermissionGrantedAfterReload(t *testing.T) {
	pub := &server.SubjectPermission{Allow: []string{natsbridge.SubjectDiscover, "gomql5.*.rpc"}}
	goUser := func(evt string) *server.User {
		return &server.User{Username: "go", Password: "go", Permissions: &server.Permissions{Publish: pub,
			Subscribe: &server.SubjectPermission{Allow: []string{natsbridge.HelloWildcard, natsbridge.ByeWildcard, "_INBOX.>", evt}}}}
	}
	opts := localOpts(-1)
	opts.Users = []*server.User{{Username: "ea", Password: "ea"}, goUser("gomql5.ok.evt.>")}
	ns := startNATS(t, opts)
	t.Cleanup(func() { stopNATS(ns) })
	url := ns.ClientURL()
	goNC, err := nats.Connect(url, newConnEvents().options(nats.UserInfo("go", "go"))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(goNC.Close)
	srv, err := natsbridge.NewServer(goNC, natsbridge.Config{HeartbeatTimeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	raw, err := nats.Connect(url, nats.UserInfo("ea", "ea"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(raw.Close)
	pubHello := func(h protocol.Hello) {
		t.Helper()
		if err := raw.Publish(natsbridge.HelloSubject(h.Node), helloBytes(t, h)); err != nil {
			t.Fatal(err)
		}
		if err := raw.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	denied := mt5test.NewNATS("late").Hello
	pubHello(denied)
	pubHello(mt5test.NewNATS("ok").Hello)
	if h := accept(t, srv).Hello(); h.Node != "ok" {
		t.Fatalf("accepted %s, want ok", h.Node)
	}
	if !errors.Is(goNC.LastError(), nats.ErrPermissionViolation) {
		t.Fatalf("LastError = %v, want the refusal of node late", goNC.LastError())
	}
	// Grant the node's event subject and announce it again.
	re := opts.Clone()
	re.Users = []*server.User{{Username: "ea", Password: "ea"}, goUser("gomql5.*.evt.>")}
	if err := ns.ReloadOptions(re); err != nil {
		t.Fatal(err)
	}
	pubHello(denied)
	if h := accept(t, srv).Hello(); h.Node != "late" {
		t.Fatalf("accepted %s, want late", h.Node)
	}
}
