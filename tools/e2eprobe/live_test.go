package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// liveEA plays GoBridge.mq5 (InpTransport=nats, InpNode empty) in a terminal
// that logs in to a broker account, as far as the live check looks: it
// connects as node "default" with login 0, then, once logged in, says bye and
// connects as the login's node; it answers account_info, terminal_info, ping
// and subscribe_ticks; after subscribe_ticks it sends the cached quote (an
// hour old on the broker's clock), then a fresh tick every liveTickEvery. The
// broker's clock is UTC. Each liveFault is one way the account or the feed
// can be wrong.
type liveEA struct {
	t     *testing.T
	url   string
	fault liveFault

	mu      sync.Mutex
	nc      *nats.Conn
	login   int64 // what the terminal is logged in as; 0 before the login
	node    string
	session string
	stop    chan struct{}
	wg      *sync.WaitGroup // this connection's goroutines
	ticking bool
	loginWG sync.WaitGroup // the login goroutine of liveProbe
}

type liveFault int

const (
	lOK          liveFault = iota
	lWrongLogin            // account_info names another login (another account's saved login)
	lNoTrade               // terminal_info: no trade server (ticks are cached quotes)
	lCachedOnly            // only the cached quote: no fresh tick ever
	lStale                 // rising ticks, but an hour behind the broker's clock (L6)
	lHelloServer           // the heartbeat hello names another server than account_info
	lStayDefault           // the login never completes: node "default" for good
	lOtherNode             // the EA ends on another login's node
	lHelloLogin            // the heartbeat hello names another login than account_info
	lCachedTwice           // the cached quote sent twice (same time_msc, 10 s old), no fresh tick
)

const (
	liveLogin     = int64(5150123)
	liveServer    = "Broker-Demo"
	liveTickEvery = 20 * time.Millisecond
)

func newLiveEA(t *testing.T, url string, fault liveFault) *liveEA {
	t.Helper()
	e := &liveEA{t: t, url: url, fault: fault}
	if err := e.connect(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.close)
	return e
}

func (e *liveEA) nodeOf(login int64) string {
	if login == 0 {
		return "default"
	}
	return strconv.FormatInt(login, 10)
}

// connect: a new NATS connection and session as the node of login, rpc and
// discover subscribed, hello sent, heartbeat started.
func (e *liveEA) connect(login int64) error {
	nc, err := nats.Connect(e.url)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.nc, e.login, e.node, e.session, e.ticking = nc, login, e.nodeOf(login), mt5test.NewSession(), false
	stop, wg := make(chan struct{}), &sync.WaitGroup{}
	e.stop, e.wg = stop, wg
	node := e.node
	e.mu.Unlock()
	if _, err := nc.Subscribe(natsbridge.RPCSubject(node), e.serve); err != nil {
		return err
	}
	if _, err := nc.Subscribe(natsbridge.SubjectDiscover, func(*nats.Msg) { _ = e.publishHello() }); err != nil {
		return err
	}
	if err := e.publishHello(); err != nil {
		return err
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		beat := time.NewTicker(modelHeartbeat)
		defer beat.Stop()
		for {
			select {
			case <-stop:
				return
			case <-beat.C:
				_ = e.publishHello()
			}
		}
	}()
	return nil
}

// logIn is the terminal finishing its login: bye for node "default", then the
// login's node (another login's with lOtherNode).
func (e *liveEA) logIn() error {
	login := liveLogin
	if e.fault == lOtherNode {
		login = 777001
	}
	e.mu.Lock()
	nc, node, session := e.nc, e.node, e.session
	e.mu.Unlock()
	b, _ := json.Marshal(map[string]string{"node": node, "session": session})
	if err := nc.Publish(natsbridge.ByeSubject(node), b); err != nil {
		return err
	}
	if err := nc.Flush(); err != nil {
		return err
	}
	e.disconnect()
	return e.connect(login)
}

// accountLogin is the login account_info and the hello report.
func (e *liveEA) accountLogin(login int64, hello bool) int64 {
	if login != 0 && (e.fault == lWrongLogin && !hello || e.fault == lHelloLogin && hello) {
		return 424242
	}
	return login
}

func (e *liveEA) publishHello() error {
	e.mu.Lock()
	h := protocol.Hello{Type: protocol.TypeHello, Proto: protocol.Version, EAVersion: "live", Build: 5000,
		Login: e.accountLogin(e.login, true), Server: "MetaQuotes-Demo", Node: e.node, Session: e.session, Transport: "nats-ws"}
	if e.login != 0 {
		h.Server = liveServer
		if e.fault == lHelloServer {
			h.Server = "Other-Server"
		}
	}
	nc := e.nc
	e.mu.Unlock()
	b, _ := json.Marshal(h)
	return nc.Publish(natsbridge.HelloSubject(h.Node), b)
}

func (e *liveEA) publishTick(timeMsc int64) {
	e.mu.Lock()
	nc, node := e.nc, e.node
	e.mu.Unlock()
	d, _ := json.Marshal(map[string]any{"symbol": "EURUSD", "time": timeMsc / 1000, "bid": 1.1, "ask": 1.2, "time_msc": timeMsc, "flags": 6})
	b, _ := json.Marshal(protocol.Envelope{Type: protocol.TypeEvent, Event: "tick", Data: d})
	_ = nc.Publish(natsbridge.EventSubject(node, "tick"), b)
}

// feed: the cached quote, then (unless lCachedOnly) a fresh tick every
// liveTickEvery until stop.
func (e *liveEA) feed(stop chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	hour := int64(time.Hour / time.Millisecond)
	if e.fault == lCachedTwice {
		// The cached quote (10 s old) is the first record and is dropped; a
		// second copy of it after the account event is counted as a fresh tick
		// by goldrec's classifier. Only 1 of the 3 required: still pending.
		recent := time.Now().UnixMilli() - 10*1000
		e.publishTick(recent)
		select {
		case <-stop:
		case <-time.After(300 * time.Millisecond):
			e.publishTick(recent)
		}
		return
	}
	e.publishTick(time.Now().UnixMilli() - hour)
	if e.fault == lCachedOnly {
		return
	}
	t := time.NewTicker(liveTickEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			ms := time.Now().UnixMilli()
			if e.fault == lStale {
				ms -= hour
			}
			e.publishTick(ms)
		}
	}
}

func (e *liveEA) serve(m *nats.Msg) {
	var req struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(m.Data, &req); err != nil {
		e.t.Error(err)
		return
	}
	e.mu.Lock()
	login, stop, wg := e.login, e.stop, e.wg
	startFeed := req.Method == mt5.MethodSubscribeTicks && !e.ticking
	if startFeed {
		e.ticking = true
		wg.Add(1) // under mu: disconnect waits after taking it
	}
	e.mu.Unlock()
	var result any = true
	switch req.Method {
	case mt5.MethodSubscribeTicks:
	case mt5.MethodAccountInfo:
		srv := ""
		if login != 0 {
			srv = liveServer
		}
		result = map[string]any{"login": e.accountLogin(login, false), "server": srv, "company": "Broker Ltd"}
	case mt5.MethodTerminalInfo:
		result = map[string]any{"connected": login != 0 && e.fault != lNoTrade, "build": 5000}
	case mt5.MethodPing:
		result = map[string]any{"time": time.Now().Unix()}
	default:
		b, _ := json.Marshal(map[string]any{"type": protocol.TypeResponse, "id": req.ID, "ok": false,
			"error": protocol.Error{Code: protocol.ErrCodeUnsupported, Message: "live: " + req.Method}})
		_ = m.Respond(b)
		return
	}
	b, _ := json.Marshal(map[string]any{"type": protocol.TypeResponse, "id": req.ID, "ok": true, "result": result})
	if err := m.Respond(b); err != nil {
		e.t.Error(err)
	}
	if startFeed {
		go e.feed(stop, wg)
	}
}

func (e *liveEA) disconnect() {
	e.mu.Lock()
	nc, stop, wg := e.nc, e.stop, e.wg
	e.mu.Unlock()
	close(stop)
	wg.Wait()
	nc.Close()
}

func (e *liveEA) close() {
	e.loginWG.Wait()
	e.mu.Lock()
	nc := e.nc
	e.mu.Unlock()
	if nc != nil && !nc.IsClosed() {
		e.disconnect()
	}
}

// liveProbe: the Go side and a liveEA with fault on one embedded NATS server;
// the EA logs in 100ms after the probe starts (unless lStayDefault).
func liveProbe(t *testing.T, fault liveFault) *probe {
	t.Helper()
	url := runNATS(t, 0)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	srv, err := natsbridge.NewServer(nc, natsbridge.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	e := newLiveEA(t, url, fault)
	if fault != lStayDefault {
		e.loginWG.Add(1)
		go func() {
			defer e.loginWG.Done()
			time.Sleep(100 * time.Millisecond)
			if err := e.logIn(); err != nil {
				t.Error(err)
			}
		}()
	}
	cfg := baseConfig()
	cfg.Live, cfg.ExpectLogin, cfg.ExpectServer, cfg.ExpectNode = true, liveLogin, liveServer, strconv.FormatInt(liveLogin, 10)
	cfg.Start, cfg.LiveBudget, cfg.LiveFresh, cfg.LivePoll, cfg.MaxLag = time.Now(), 2*time.Second, 3, 50*time.Millisecond, time.Minute
	cfg.LiveDir = t.TempDir()
	return &probe{cfg: cfg, acc: srv, nc: nc}
}

func TestLive(t *testing.T) {
	p := liveProbe(t, lOK)
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "EA live connected: login=0 server=\"MetaQuotes-Demo\"",
		"NATS node=default ", "live: node default while the terminal logs in; waiting for node <login>",
		"EA live connected: login=<login> server=\"Broker-Demo\"", "NATS node=<login> ",
		"live: ok login=<login> server=\"Broker-Demo\" node=<login> transport=nats-ws symbol=EURUSD fresh=",
		"reason=ok conn=1 ", "probe: ok\n")
	if strings.Contains(out, strconv.FormatInt(liveLogin, 10)) {
		t.Errorf("the login is in the output:\n%s", out)
	}
	// The records are goldrec's: the account event names the login.
	ev, err := os.ReadFile(filepath.Join(p.cfg.LiveDir, "events.jsonl"))
	if err != nil || !strings.Contains(string(ev), `"kind":"account"`) {
		t.Errorf("events.jsonl: %v\n%s", err, ev)
	}
}

func TestLiveFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  liveFault
		substr string
		atOnce bool // a definite verdict: fails well before the budget
	}{
		{"wrong login", lWrongLogin, "goldrec's live classifier: reason=wrong_account", true},
		{"no trade server", lNoTrade, "waiting=connected", false},
		{"cached quote twice", lCachedTwice, "no live EURUSD tick within the 2s live budget: goldrec's live classifier: reason=pending conn=1 records=2 fresh=1/3 waiting=ticks", false},
		{"cached quote only", lCachedOnly, "no live EURUSD tick within the 2s live budget: goldrec's live classifier: reason=pending conn=1 records=1 fresh=0/3 waiting=ticks", false},
		{"stale ticks", lStale, "goldrec's live classifier: reason=stale_ticks", true},
		{"hello server", lHelloServer, `the EA's hello says login <login> server "Other-Server"`, false},
		{"hello login", lHelloLogin, `the EA's hello says login 424242 server "Broker-Demo"`, false},
		{"stays default", lStayDefault, "stayed on node default for the 2s live budget", false},
		{"other node", lOtherNode, "the EA announced node 777001, want <login>", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := liveProbe(t, tc.fault)
			out, err := runProbe(t, p)
			if took := time.Since(p.cfg.Start); tc.atOnce && took > p.cfg.LiveBudget/2 {
				t.Errorf("failed after %v: a definite verdict must not wait for the %v budget", took, p.cfg.LiveBudget)
			}
			var ce *checkError
			if !errors.As(err, &ce) || ce.check != "live" || !strings.Contains(p.mask(err.Error()), tc.substr) {
				t.Fatalf("err = %v, want a live failure containing %q (login masked)", err, tc.substr)
			}
			if strings.Contains(out+p.mask(err.Error()), strconv.FormatInt(liveLogin, 10)) {
				t.Errorf("the login is in the output:\n%s", out)
			}
		})
	}
}

// With -live the EA's first hello must come within the budget too, not
// within -accept-wait (10 minutes by default).
func TestLiveNoEA(t *testing.T) {
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	cfg := baseConfig()
	cfg.AcceptWait = 10 * time.Second
	cfg.Live, cfg.ExpectLogin, cfg.ExpectServer = true, liveLogin, liveServer
	cfg.Start, cfg.LiveBudget, cfg.LiveFresh, cfg.LivePoll, cfg.MaxLag = time.Now(), 300*time.Millisecond, 1, 50*time.Millisecond, time.Minute
	cfg.LiveDir = t.TempDir()
	_, err = runProbe(t, &probe{cfg: cfg, acc: srv})
	wantFail(t, err, "accept", "no EA within ")
	if took := time.Since(cfg.Start); took > 2*time.Second {
		t.Errorf("accept failed after %v, want it at the %v live budget", took, cfg.LiveBudget)
	}
}

// The direct transport has no node and no heartbeat hello: account_info and
// the classifier decide.
func TestLiveDirect(t *testing.T) {
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := mt5test.New("tok")
	stop := make(chan struct{})
	var once sync.Once
	ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) {
		once.Do(func() {
			go func() {
				hour := time.Now().UnixMilli() - int64(time.Hour/time.Millisecond)
				_ = ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": hour, "bid": 1.1, "ask": 1.2})
				tk := time.NewTicker(liveTickEvery)
				defer tk.Stop()
				for {
					select {
					case <-stop:
						return
					case <-tk.C:
						_ = ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time_msc": time.Now().UnixMilli(), "bid": 1.1, "ask": 1.2})
					}
				}
			}()
		})
		return true, nil
	}
	ea.Handlers[mt5.MethodAccountInfo] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"login": liveLogin, "server": liveServer, "company": "Broker Ltd"}, nil
	}
	ea.Handlers[mt5.MethodTerminalInfo] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"connected": true}, nil
	}
	ea.Handlers[mt5.MethodPing] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"time": time.Now().Unix()}, nil
	}
	if err := ea.Dial(srv.Addr().String()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(stop); ea.Close() })
	cfg := baseConfig()
	cfg.Live, cfg.ExpectLogin, cfg.ExpectServer = true, liveLogin, liveServer
	cfg.Start, cfg.LiveBudget, cfg.LiveFresh, cfg.LivePoll, cfg.MaxLag = time.Now(), 2*time.Second, 2, 50*time.Millisecond, time.Minute
	cfg.LiveDir = t.TempDir()
	out, err := runProbe(t, &probe{cfg: cfg, acc: srv})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "live: ok login=<login> server=\"Broker-Demo\" node=- transport=direct ", "probe: ok\n")
}

func TestLiveUsage(t *testing.T) {
	for _, tc := range []struct {
		env  string
		args []string
	}{
		{"", []string{"-live", "-expect-server", "S", "-live-dir", "d"}},    // no MT5_LOGIN
		{"12x", []string{"-live", "-expect-server", "S", "-live-dir", "d"}}, // not digits
		{"0", []string{"-live", "-expect-server", "S", "-live-dir", "d"}},   // logged out
		{"4242", []string{"-live", "-live-dir", "d"}},                       // no server
		{"4242", []string{"-live", "-expect-server", "S"}},                  // no dir
		{"4242", []string{"-expect-server", "S"}},                           // without -live
		{"4242", []string{"-live", "-expect-server", "S", "-live-dir", "d", "-live-fresh", "0"}},
		{"4242", []string{"-live", "-expect-server", "S", "-live-dir", "d", "-transport", "nats", "-checks", "node", "-set-login", "true"}},
	} {
		t.Setenv("MT5_LOGIN", tc.env)
		var out, errb strings.Builder
		if rc := realMain(tc.args, &out, &errb); rc != 2 {
			t.Errorf("MT5_LOGIN=%q %v: exit %d, want 2 (stdout %q stderr %q)", tc.env, tc.args, rc, out.String(), errb.String())
		}
		if strings.Contains(out.String()+errb.String(), "4242") {
			t.Errorf("%v: the login is in the output: %q %q", tc.args, out.String(), errb.String())
		}
	}
}
