package record

// The recorder over the NATS transport (the default): an embedded
// nats-server, a natsbridge.Server as Config.Server and mt5test.NATSFakeEA
// as the terminal. Synchronisation is by channels, NATS flushes and bounded
// condition waits on the recorder's status; no test sleeps to let something
// happen.

import (
	"context"
	"net"
	"path/filepath"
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

// Both transports' servers are recorder sources.
var (
	_ Acceptor = (*mt5.Server)(nil)
	_ Acceptor = (*natsbridge.Server)(nil)
)

const natsNode = "777001"

// startNATSServer starts an embedded nats-server on 127.0.0.1:port (-1 =
// random). The caller stops it with stopNATSServer, so a test can restart it
// on the same port; Cleanup stops it too (Shutdown is idempotent).
func startNATSServer(t *testing.T, port int) *server.Server {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: port, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { stopNATSServer(ns) })
	return ns
}

func stopNATSServer(ns *server.Server) {
	ns.Shutdown()
	ns.WaitForShutdown()
}

// reconnectOpts reconnects fast and forever and signals each reconnect.
func reconnectOpts(reconnected chan struct{}) []nats.Option {
	return []nats.Option{nats.ReconnectWait(10 * time.Millisecond), nats.ReconnectJitter(0, 0), nats.MaxReconnects(-1),
		nats.ReconnectHandler(func(*nats.Conn) {
			select {
			case reconnected <- struct{}{}:
			default:
			}
		})}
}

// natsTerm is the terminal behind one NATSFakeEA (one session). As on the EA,
// ticks reach Go only while the symbol is subscribed, and a discover clears
// the subscriptions before the hello that answers it.
type natsTerm struct {
	ea *mt5test.NATSFakeEA

	mu         sync.Mutex
	subscribed bool
	selectErr  bool
	login      int64
	connected  bool
	// subs fires on every subscribe_ticks that turns the subscription on.
	subs   chan struct{}
	clears atomic.Int32
}

func newNATSTerm(login int64, connected bool) *natsTerm {
	f := &natsTerm{ea: mt5test.NewNATS(natsNode), login: login, connected: connected, subs: make(chan struct{}, 16)}
	ea := f.ea
	ea.OnDiscover = func() {
		f.mu.Lock()
		f.subscribed = false
		f.mu.Unlock()
		f.clears.Add(1)
	}
	ea.Handlers["account_info"] = func(map[string]any) (any, *protocol.Error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return map[string]any{"login": f.login, "server": "Broker-Live", "company": "Poll Company", "trade_allowed": true}, nil
	}
	ea.Handlers["terminal_info"] = func(map[string]any) (any, *protocol.Error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return map[string]any{"connected": f.connected, "build": 6300}, nil
	}
	ea.Handlers["symbol_select"] = func(map[string]any) (any, *protocol.Error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.selectErr {
			return nil, &protocol.Error{Code: -4, Message: "symbol 'XAUUSD' not found"}
		}
		return true, nil
	}
	ea.Handlers["symbol_info"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"name": "XAUUSD", "select": true}, nil
	}
	ea.Handlers["symbol_info_tick"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"bid": 4001.1, "ask": 4001.4, "time_msc": 1762268400000}, nil
	}
	ea.Handlers["symbols_get"] = func(map[string]any) (any, *protocol.Error) { return []string{"XAUUSD.r"}, nil }
	ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) {
		f.mu.Lock()
		was := f.subscribed
		f.subscribed = true
		f.mu.Unlock()
		if !was {
			select {
			case f.subs <- struct{}{}:
			default:
			}
		}
		return true, nil
	}
	return f
}

func (f *natsTerm) connect(t *testing.T, url string, opts ...nats.Option) {
	t.Helper()
	if err := f.ea.Connect(url, opts...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.ea.Close() })
}

// tick publishes one XAUUSD tick if the symbol is subscribed, as the EA's
// tick poll does, and reports whether it did.
func (f *natsTerm) tick(t *testing.T, msc int64) bool {
	t.Helper()
	f.mu.Lock()
	on := f.subscribed
	f.mu.Unlock()
	if !on {
		return false
	}
	if err := f.ea.SendEvent("tick", map[string]any{"symbol": "XAUUSD", "time_msc": msc, "bid": 4001.1, "ask": 4001.4}); err != nil {
		t.Fatal(err)
	}
	if err := f.ea.Flush(); err != nil {
		t.Fatal(err)
	}
	return true
}

func (f *natsTerm) setSelectErr(v bool) {
	f.mu.Lock()
	f.selectErr = v
	f.mu.Unlock()
}

func (f *natsTerm) setLogin(login int64, connected bool) {
	f.mu.Lock()
	f.login, f.connected = login, connected
	f.mu.Unlock()
}

func waitSub(t *testing.T, f *natsTerm, what string) {
	t.Helper()
	select {
	case <-f.subs:
	case <-time.After(5 * time.Second):
		t.Fatalf("no subscribe_ticks: %s", what)
	}
}

// natsRecorder runs a recorder whose Server is a natsbridge.Server on nc,
// writing to dir. stop ends the run, closes the bridge Server and the store,
// and fails the test if Run returned an error.
func natsRecorder(t *testing.T, nc *nats.Conn, dir string, adjust func(*Config)) (*Recorder, func()) {
	t.Helper()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := natsbridge.NewServer(nc, natsbridge.Config{HeartbeatTimeout: time.Minute,
		Config: mt5.Config{PingInterval: time.Minute, Logger: quiet()}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Store: st, Log: quiet(), Server: srv, BrokerSymbol: "XAUUSD",
		FlushEvery: 10 * time.Millisecond, HealthEvery: 10 * time.Millisecond, ResyncQuiet: time.Hour, SelectRetry: 20 * time.Millisecond}
	if adjust != nil {
		adjust(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
			srv.Close()
			st.Close()
		})
	}
	t.Cleanup(stop)
	return r, stop
}

func goNATS(t *testing.T, url string, opts ...nats.Option) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func countKinds(ev []map[string]any) map[string]int {
	k := map[string]int{}
	for _, e := range ev {
		k[e["kind"].(string)]++
	}
	return k
}

// Prices recorded over NATS: hello, health poll, symbol, subscription and
// ticks all go through the bridge, and the records say so.
func TestNATSPricesRecorded(t *testing.T) {
	ns := startNATSServer(t, -1)
	dir := t.TempDir()
	r, stop := natsRecorder(t, goNATS(t, ns.ClientURL()), dir, nil)
	f := newNATSTerm(777001, true)
	f.connect(t, ns.ClientURL())
	waitSub(t, f, "after Accept")
	f.tick(t, 1762268400100)
	f.tick(t, 1762268400200)
	waitUntil(t, "two ticks", func() bool { return r.Snapshot().Ticks == 2 })
	stop()

	pr := readLines(t, filepath.Join(dir, "prices.jsonl"))
	if len(pr) != 2 || pr[1]["provider_time_msc"] != float64(1762268400200) || pr[1]["login"] != float64(777001) ||
		pr[1]["trade_server_connected"] != true || pr[1]["conn"] != float64(1) {
		t.Fatalf("prices: %v", pr)
	}
	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	tc := eventsOf(ev, "terminal_connected")
	if len(tc) != 1 || tc[0]["remote"] != "nats:"+natsNode+"/"+f.ea.Hello.Session {
		t.Fatalf("terminal_connected: %v", tc)
	}
	if rs := eventsOf(ev, "run_start"); len(rs) != 1 || rs[0]["prices_enabled"] != true {
		t.Fatalf("run_start: %v", rs)
	}
}

// The EA comes back with a new session (terminal restart, login change):
// the bridge closes the old Terminal, the recorder accepts the new one,
// subscribes again and ticks resume on connection 2.
func TestNATSSessionReplaced(t *testing.T) {
	ns := startNATSServer(t, -1)
	dir := t.TempDir()
	r, stop := natsRecorder(t, goNATS(t, ns.ClientURL()), dir, nil)
	f1 := newNATSTerm(777001, true)
	f1.connect(t, ns.ClientURL())
	waitSub(t, f1, "first session")
	f1.tick(t, 1762268400100)
	waitUntil(t, "the first session's tick", func() bool { return r.Snapshot().Ticks == 1 })
	f1.ea.Close() // gone without a bye

	f2 := newNATSTerm(777001, true)
	f2.connect(t, ns.ClientURL())
	waitSub(t, f2, "the new session, after Accept")
	f2.tick(t, 1762268400200)
	waitUntil(t, "the new session's tick", func() bool { return r.Snapshot().Ticks == 2 })
	stop()

	pr := readLines(t, filepath.Join(dir, "prices.jsonl"))
	if len(pr) != 2 || pr[0]["conn"] != float64(1) || pr[1]["conn"] != float64(2) {
		t.Fatalf("prices: %v", pr)
	}
	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	tc := eventsOf(ev, "terminal_connected")
	if len(tc) != 2 || tc[1]["remote"] != "nats:"+natsNode+"/"+f2.ea.Hello.Session {
		t.Fatalf("terminal_connected: %v", tc)
	}
	if td := eventsOf(ev, "terminal_disconnected"); len(td) != 2 || td[0]["conn"] != float64(1) {
		t.Fatalf("terminal_disconnected: %v", td)
	}
}

// The NATS server restarts under a running recorder. goldrec's connection
// reconnects (MaxReconnects -1); the EA, as GoBridge.mq5 NatsLost/NatsConnect
// does, reconnects as a new session with no tick subscriptions. The bridge
// closes the old Terminal (no responders, or replaced by the new session),
// the recorder accepts the new one and subscribes again, and ticks resume on
// connection 2.
func TestNATSServerRestart(t *testing.T) {
	ns := startNATSServer(t, -1)
	port := ns.Addr().(*net.TCPAddr).Port
	url := ns.ClientURL()
	goUp := make(chan struct{}, 4)
	nc := goNATS(t, url, reconnectOpts(goUp)...)
	dir := t.TempDir()
	r, stop := natsRecorder(t, nc, dir, nil)
	f1 := newNATSTerm(777001, true)
	f1.connect(t, url, nats.NoReconnect())
	waitSub(t, f1, "before the restart")
	f1.tick(t, 1762268400100)
	waitUntil(t, "the tick before the restart", func() bool { return r.Snapshot().Ticks == 1 })

	stopNATSServer(ns)
	startNATSServer(t, port)
	select {
	case <-goUp:
	case <-time.After(10 * time.Second):
		t.Fatal("goldrec's NATS connection did not reconnect")
	}
	// goldrec re-sent its subscriptions (hello, bye); make sure the new server has them.
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	f2 := newNATSTerm(777001, true)
	f2.connect(t, url)
	waitSub(t, f2, "the EA's new session after the restart")
	f2.tick(t, 1762268400200)
	waitUntil(t, "the tick after the restart", func() bool { return r.Snapshot().Ticks == 2 })
	stop()

	pr := readLines(t, filepath.Join(dir, "prices.jsonl"))
	if len(pr) != 2 || pr[1]["conn"] != float64(2) || pr[1]["provider_time_msc"] != float64(1762268400200) {
		t.Fatalf("prices: %v", pr)
	}
	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	tc := eventsOf(ev, "terminal_connected")
	if len(tc) != 2 || tc[1]["remote"] != "nats:"+natsNode+"/"+f2.ea.Hello.Session {
		t.Fatalf("terminal_connected: %v", tc)
	}
}

// F3, one controlling Go process: goldrec restarts. The new process's
// natsbridge.NewServer sends discover, the EA clears its tick subscriptions
// before it answers with its hello (same session), and goldrec subscribes
// again after Accept, so ticks resume. No quiet resync helps here
// (ResyncQuiet is an hour): only the subscribe after Accept does.
func TestNATSGoldrecRestartResubscribesAfterDiscover(t *testing.T) {
	ns := startNATSServer(t, -1)
	url := ns.ClientURL()
	dir1 := t.TempDir()
	nc1 := goNATS(t, url)
	r1, stop1 := natsRecorder(t, nc1, dir1, nil)
	f := newNATSTerm(777001, true)
	f.connect(t, url)
	waitSub(t, f, "first goldrec")
	f.tick(t, 1762268400100)
	waitUntil(t, "the first goldrec's tick", func() bool { return r1.Snapshot().Ticks == 1 })
	stop1()
	nc1.Close()
	if n := f.clears.Load(); n != 0 {
		t.Fatalf("%d discovers before the restart, want 0", n)
	}

	dir2 := t.TempDir()
	r2, stop2 := natsRecorder(t, goNATS(t, url), dir2, nil)
	waitSub(t, f, "second goldrec, after its discover and Accept")
	if n := f.clears.Load(); n != 1 {
		t.Fatalf("the EA saw %d discovers, want 1 (the second goldrec's)", n)
	}
	f.tick(t, 1762268400200)
	waitUntil(t, "the second goldrec's tick", func() bool { return r2.Snapshot().Ticks == 1 })
	stop2()

	pr := readLines(t, filepath.Join(dir2, "prices.jsonl"))
	if len(pr) != 1 || pr[0]["provider_time_msc"] != float64(1762268400200) {
		t.Fatalf("second run prices: %v", pr)
	}
	tc := eventsOf(readLines(t, filepath.Join(dir2, "events.jsonl")), "terminal_connected")
	if len(tc) != 1 || tc[0]["remote"] != "nats:"+natsNode+"/"+f.ea.Hello.Session {
		t.Fatalf("second run must find the same session through discover: %v", tc)
	}
}

// A stray discover (a second Go process starting on the same NATS server,
// which the docs rule out) clears goldrec's subscription without telling it.
// The Terminal stays the same, ticks stop, and goldrec's quiet resync
// re-subscribes while the trade server is connected, so ticks resume on
// connection 1.
func TestNATSStrayDiscoverRecoveredByQuietResync(t *testing.T) {
	ns := startNATSServer(t, -1)
	url := ns.ClientURL()
	dir := t.TempDir()
	r, stop := natsRecorder(t, goNATS(t, url), dir, func(c *Config) { c.ResyncQuiet = 100 * time.Millisecond })
	f := newNATSTerm(777001, true)
	f.connect(t, url)
	waitSub(t, f, "after Accept")
	f.tick(t, 1762268400100)
	waitUntil(t, "the tick before the discover", func() bool { return r.Snapshot().Ticks == 1 })

	other := goNATS(t, url)
	if err := other.Publish(natsbridge.SubjectDiscover, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := other.Flush(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the EA to clear on discover", func() bool { return f.clears.Load() == 1 })
	waitSub(t, f, "the quiet resync after the discover")
	if !f.tick(t, 1762268400200) {
		t.Fatal("not subscribed after the resync")
	}
	waitUntil(t, "the tick after the resync", func() bool { return r.Snapshot().Ticks == 2 })
	stop()

	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	if k := countKinds(ev); k["terminal_connected"] != 1 || k["symbol_resync"] < 1 {
		t.Fatalf("events: %v", k)
	}
	if rs := eventsOf(ev, "symbol_resync"); rs[len(rs)-1]["reason"] != "no_ticks" {
		t.Fatalf("symbol_resync: %v", rs)
	}
	if pr := readLines(t, filepath.Join(dir, "prices.jsonl")); len(pr) != 2 || pr[1]["conn"] != float64(1) {
		t.Fatalf("prices: %v", pr)
	}
}

// The health poll runs over NATS: the account arrives after the hello (login
// 0, no trade server) and is taken from account_info and terminal_info.
func TestNATSHealthPoll(t *testing.T) {
	ns := startNATSServer(t, -1)
	dir := t.TempDir()
	r, stop := natsRecorder(t, goNATS(t, ns.ClientURL()), dir, nil)
	f := newNATSTerm(0, false)
	f.ea.Hello.Login = 0
	f.connect(t, ns.ClientURL())
	waitSub(t, f, "after Accept")
	f.setLogin(777001, true)
	waitUntil(t, "the poll to see the account", func() bool {
		s := r.Snapshot()
		return s.TerminalLogin == 777001 && s.TerminalServer == "Broker-Live" && s.TradeServerConnected
	})
	f.tick(t, 1762268400100)
	waitUntil(t, "the tick", func() bool { return r.Snapshot().Ticks == 1 })
	stop()

	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	acct := eventsOf(ev, "account")
	if len(acct) != 2 || acct[0]["login"] != float64(0) || acct[1]["login"] != float64(777001) || acct[1]["conn"] != float64(1) {
		t.Fatalf("account events: %v", acct)
	}
	if ti := eventsOf(ev, "terminal_info"); len(ti) != 2 || ti[1]["trade_server_connected"] != true {
		t.Fatalf("terminal_info events: %v", ti)
	}
	pr := readLines(t, filepath.Join(dir, "prices.jsonl"))
	if len(pr) != 1 || pr[0]["login"] != float64(777001) || pr[0]["server_time"] != float64(1700000000) {
		t.Fatalf("prices: %v", pr)
	}
}

// The symbol retry runs over NATS: the terminal refuses the symbol, goldrec
// records why (with candidates) and asks again on the same connection until
// it is accepted, then subscribes.
func TestNATSSymbolRetry(t *testing.T) {
	ns := startNATSServer(t, -1)
	dir := t.TempDir()
	r, stop := natsRecorder(t, goNATS(t, ns.ClientURL()), dir, nil)
	f := newNATSTerm(777001, true)
	f.setSelectErr(true)
	f.connect(t, ns.ClientURL())
	waitUntil(t, "the select error", func() bool { return r.Snapshot().LastError != "" })
	select {
	case <-f.subs:
		t.Fatal("subscribed while the symbol was refused")
	default:
	}
	f.setSelectErr(false)
	waitSub(t, f, "after the retried select")
	f.tick(t, 1762268400100)
	waitUntil(t, "the tick", func() bool { return r.Snapshot().Ticks == 1 })
	if e := r.Snapshot().LastError; e != "" {
		t.Fatalf("error still in status after the select succeeded: %q", e)
	}
	stop()

	ev := readLines(t, filepath.Join(dir, "events.jsonl"))
	q := unavailable(ev)
	if len(q) != 1 || q[0]["error"] != "mt5 error -4: symbol 'XAUUSD' not found" {
		t.Fatalf("unavailable events: %v", q)
	}
	if c, ok := q[0]["candidates"].([]any); !ok || len(c) != 1 || c[0] != "XAUUSD.r" {
		t.Fatalf("candidates: %v", q[0])
	}
	if k := countKinds(ev); k["terminal_connected"] != 1 || k["instrument"] != 1 {
		t.Fatalf("the connection must survive the retries: %v", k)
	}
}
