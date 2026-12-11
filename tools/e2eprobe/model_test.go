package main

import (
	"context"
	"encoding/json"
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

// modelEA plays GoBridge.mq5 with InpTransport=nats and InpNode empty, as far
// as the clients, restart and node checks look:
//
//   - one set of tick subscriptions for the whole EA (g_subs), whichever Go
//     client asked; unsubscribe_ticks("") empties it;
//   - the quote never changes (a terminal without an account), so a symbol's
//     tick goes out once, when it is new to the set (g_sub_last);
//   - discover is answered with the hello, nothing else changes;
//   - the node is the login, or "default" without one. When it changes, the
//     EA says bye for the old (node, session), drops the connection and
//     connects as the new node with a new session and no subscriptions.
//
// Unlike mt5test.NATSFakeEA it sees the reply subject of each request, so a
// fault can key subscriptions by Go client. Each modelFault is one way the
// EA could depart from that.
type modelEA struct {
	t     *testing.T
	url   string
	fault modelFault

	mu      sync.Mutex
	login   string
	nc      *nats.Conn
	node    string
	session string
	subs    map[string]map[string]bool // client ("" unless mPerClient) -> symbols
	stop    chan struct{}
	hbDone  chan struct{}
}

type modelFault int

const (
	mOK                    modelFault = iota
	mResendOnSubscribe                // every subscribe_ticks sends the tick again
	mPerClient                        // each Go client has its own subscriptions
	mUnsubAllKeepsOthers              // unsubscribe_ticks("") clears nothing another client asked for
	mResetOnDiscover                  // discover clears the subscriptions
	mNewSessionOnDiscover             // discover makes the EA reconnect
	mNoBye                            // node change without a bye
	mNoNodeChange                     // the login change goes unnoticed
	mKeepSubsOnNodeChange             // the new node streams the old subscriptions unasked
	mTransportOnNodeChange            // the new node comes back over another transport
	mOldHelloNoBye                    // the old node says hello, not bye, then reconnects as the new node
)

const modelHeartbeat = 20 * time.Millisecond

func newModelEA(t *testing.T, url string, fault modelFault) *modelEA {
	t.Helper()
	e := &modelEA{t: t, url: url, fault: fault, login: "0", subs: map[string]map[string]bool{}}
	if err := e.connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.close)
	return e
}

// connect is NatsConnect + NatsOnReady: new session, subscriptions cleared
// (unless mKeepSubsOnNodeChange), rpc and discover subscribed, hello sent.
func (e *modelEA) connect() error {
	nc, err := nats.Connect(e.url)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.nc, e.node, e.session = nc, nodeFor(e.login), mt5test.NewSession()
	kept := e.fault == mKeepSubsOnNodeChange && len(e.subs) > 0
	if !kept {
		e.subs = map[string]map[string]bool{}
	}
	node := e.node
	e.mu.Unlock()
	if _, err := nc.Subscribe(natsbridge.RPCSubject(node), e.serve); err != nil {
		return err
	}
	if _, err := nc.Subscribe(natsbridge.SubjectDiscover, e.discover); err != nil {
		return err
	}
	if err := e.publishHello(); err != nil {
		return err
	}
	if kept { // PollTicks: g_sub_last is zero for every kept symbol
		e.mu.Lock()
		for _, set := range e.subs {
			for range set {
				e.publishTick()
			}
		}
		e.mu.Unlock()
	}
	if err := nc.Flush(); err != nil {
		return err
	}
	stop, done := make(chan struct{}), make(chan struct{})
	e.mu.Lock()
	e.stop, e.hbDone = stop, done
	e.mu.Unlock()
	go e.heartbeat(stop, done)
	return nil
}

func (e *modelEA) heartbeat(stop, done chan struct{}) {
	defer close(done)
	tk := time.NewTicker(modelHeartbeat)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			_ = e.publishHello()
		}
	}
}

func (e *modelEA) publishHello() error {
	e.mu.Lock()
	h := protocol.Hello{Type: protocol.TypeHello, Proto: protocol.Version, EAVersion: "model", Build: 5000,
		Server: "Demo", Node: e.node, Session: e.session, Transport: "nats-tcp"}
	if e.fault == mTransportOnNodeChange && e.node != "default" {
		h.Transport = "nats-ws"
	}
	nc := e.nc
	e.mu.Unlock()
	b, _ := json.Marshal(h)
	return nc.Publish(natsbridge.SubjectHello, b)
}

// publishTick sends the unchanging quote. Called with e.mu held.
func (e *modelEA) publishTick() {
	d, _ := json.Marshal(tickData)
	b, _ := json.Marshal(protocol.Envelope{Type: protocol.TypeEvent, Event: "tick", Data: d})
	if err := e.nc.Publish(natsbridge.EventSubject(e.node, "tick"), b); err != nil {
		e.t.Error(err)
	}
}

func (e *modelEA) serve(m *nats.Msg) {
	var req struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Symbol string `json:"symbol"`
	}
	if err := json.Unmarshal(m.Data, &req); err != nil {
		e.t.Error(err)
		return
	}
	client := ""
	if e.fault == mPerClient { // the reply inbox is per NATS connection
		client = m.Reply[:strings.LastIndex(m.Reply, ".")]
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	res := map[string]any{"type": protocol.TypeResponse, "id": req.ID, "ok": true, "result": true}
	tick := false
	switch req.Method {
	case mt5.MethodSubscribeTicks:
		set := e.subs[client]
		if set == nil {
			set = map[string]bool{}
			e.subs[client] = set
		}
		tick = !set[req.Symbol] || e.fault == mResendOnSubscribe
		set[req.Symbol] = true
	case mt5.MethodUnsubscribeTicks:
		switch {
		case req.Symbol != "":
			delete(e.subs[client], req.Symbol)
		case e.fault == mUnsubAllKeepsOthers:
			// Keeps the symbols the first client asked for (as if each
			// client's unsubscribe only touched its own).
		default:
			e.subs = map[string]map[string]bool{}
		}
	default:
		res = map[string]any{"type": protocol.TypeResponse, "id": req.ID, "ok": false,
			"error": protocol.Error{Code: protocol.ErrCodeUnsupported, Message: "model: " + req.Method}}
	}
	b, _ := json.Marshal(res)
	if err := m.Respond(b); err != nil {
		e.t.Error(err)
	}
	if tick {
		e.publishTick()
	}
}

func (e *modelEA) discover(*nats.Msg) {
	switch e.fault {
	case mResetOnDiscover:
		e.mu.Lock()
		e.subs = map[string]map[string]bool{}
		e.mu.Unlock()
	case mNewSessionOnDiscover:
		go func() { // not from this connection's callback
			e.disconnect()
			if err := e.connect(); err != nil {
				e.t.Error(err)
			}
		}()
		return
	}
	_ = e.publishHello()
}

func (e *modelEA) disconnect() {
	e.mu.Lock()
	nc, stop, done := e.nc, e.stop, e.hbDone
	e.mu.Unlock()
	close(stop)
	<-done
	nc.Close()
}

func (e *modelEA) close() {
	e.mu.Lock()
	nc := e.nc
	e.mu.Unlock()
	if nc != nil && !nc.IsClosed() {
		e.disconnect()
	}
}

// setLogin is the probe's SetLogin: the EA's next heartbeat notices a node
// change, says bye (NatsShutdown) and connects as the new node.
func (e *modelEA) setLogin(_ context.Context, login string) error {
	e.mu.Lock()
	old := nodeFor(e.login)
	e.login = login
	node, session, nc := e.node, e.session, e.nc
	e.mu.Unlock()
	if nodeFor(login) == old || e.fault == mNoNodeChange {
		return nil
	}
	if e.fault == mOldHelloNoBye {
		// The old node says hello, not bye, then goes away: a probe that
		// takes any hello of the old session as the bye must not pass.
		if err := e.publishHello(); err != nil {
			return err
		}
		if err := nc.Flush(); err != nil {
			return err
		}
	}
	if e.fault != mNoBye && e.fault != mOldHelloNoBye {
		b, _ := json.Marshal(map[string]string{"node": node, "session": session})
		if err := nc.Publish(natsbridge.SubjectBye, b); err != nil {
			return err
		}
		if err := nc.Flush(); err != nil {
			return err
		}
	}
	e.disconnect()
	return e.connect()
}

// modelProbe: the Go side (with HeartbeatTimeout hb, 0 = default) and a
// modelEA with fault, on one embedded NATS server.
func modelProbe(t *testing.T, fault modelFault, hb time.Duration) (*probe, *modelEA) {
	t.Helper()
	url := runNATS(t, 0)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	bridge := natsbridge.Config{HeartbeatTimeout: hb}
	srv, err := natsbridge.NewServer(nc, bridge)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	e := newModelEA(t, url, fault)
	cfg := baseConfig()
	cfg.TickWait, cfg.ReconnectWait = 2*time.Second, 3*time.Second
	cfg.Dial = func() (*nats.Conn, error) { return nats.Connect(url) }
	cfg.SetLogin, cfg.SetLoginDesc = e.setLogin, "model login"
	cfg.NodeLogins = []string{"424242", "777001", "0"}
	cfg.NodeWait, cfg.ByeClose = 3*time.Second, time.Second
	return &probe{cfg: cfg, acc: srv, nc: nc, bridge: bridge}, e
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestClients(t *testing.T) {
	p, _ := modelProbe(t, mOK, 0)
	p.cfg.Clients = true
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "clients: ok second client on node=default session=",
		"its subscribe_ticks EURUSD: no tick in 3 hellos (shares the first client's subscription); after its unsubscribe_ticks(all) the first client's subscribe_ticks gave a new tick (",
		"delivered to both clients", "probe: ok\n")
}

func TestClientsFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  modelFault
		substr string
	}{
		{"every subscribe sends a tick", mResendOnSubscribe, "the first client's repeated subscribe_ticks EURUSD brought a tick"},
		{"subscriptions per client", mPerClient, "the second client's subscribe_ticks EURUSD brought a tick"},
		{"unsubscribe all keeps the other client's", mUnsubAllKeepsOthers, "the second client no longer removes the first one's subscription"},
		{"discover reconnects", mNewSessionOnDiscover, "want the first client's node default session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := modelProbe(t, tc.fault, 0)
			p.cfg.Clients = true
			_, err := runProbe(t, p)
			wantFail(t, err, "clients", tc.substr)
		})
	}
}

func TestRestart(t *testing.T) {
	p, _ := modelProbe(t, mOK, 0)
	p.cfg.Restart = true
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "restart: ok node=default session ",
		" found again; the dead process's subscription was kept (subscribe_ticks EURUSD gave no tick in 3 hellos); tick after unsubscribe_ticks(all) + subscribe_ticks",
		"\nrestart: tick EURUSD ", "probe: ok\n")
}

func TestRestartFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  modelFault
		substr string
	}{
		{"discover resets the subscriptions", mResetOnDiscover, "the EA no longer keeps the dead process's tick subscriptions"},
		{"every subscribe sends a tick", mResendOnSubscribe, "the restarted process's repeated subscribe_ticks EURUSD brought a tick"},
		{"discover reconnects", mNewSessionOnDiscover, "want the running EA's node default session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := modelProbe(t, tc.fault, 0)
			p.cfg.Restart = true
			_, err := runProbe(t, p)
			wantFail(t, err, "restart", tc.substr)
		})
	}
}

func TestNode(t *testing.T) {
	p, _ := modelProbe(t, mOK, 0)
	p.cfg.Node = true
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, out, "node: ok login 424242: node default -> 424242 (session ",
		"node: ok login 777001: node 424242 -> 777001 (session ",
		"node: ok login 0: node 777001 -> default (session ",
		"old terminal closed ", "after the bye with mt5: terminal connection closed; no tick in 3 hellos before subscribe_ticks",
		"\nnode: tick EURUSD ", "probe: ok\n")
	if n := strings.Count(out, "\nnode: tick EURUSD "); n != 3 {
		t.Errorf("%d node ticks, want 3:\n%s", n, out)
	}
}

func TestNodeFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  modelFault
		substr string
	}{
		{"no bye", mNoBye, "login 424242: node 424242 announced (session "},
		{"old node's hello is no bye", mOldHelloNoBye, "login 424242: node 424242 announced (session "},
		{"change unnoticed", mNoNodeChange, "login 424242: no bye from node default session "},
		{"subscriptions kept", mKeepSubsOnNodeChange, "login 424242: gomql5.424242.evt.tick on node 424242 before Go subscribed"},
		{"transport changes", mTransportOnNodeChange, "login 424242: accepted node=424242 session="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := modelProbe(t, tc.fault, 0)
			p.cfg.Node = true
			_, err := runProbe(t, p)
			wantFail(t, err, "node", tc.substr)
		})
	}
}

// The checks run in the order large, clients, restart, node, reconnect, each
// on the Terminal the one before left.
func TestAllNATSChecks(t *testing.T) {
	p, e := modelProbe(t, mOK, 0)
	p.cfg.Clients, p.cfg.Restart, p.cfg.Node, p.cfg.Reconnect = true, true, true, true
	p.cfg.Disrupt, p.cfg.DisruptDesc = func(context.Context) error {
		e.disconnect()
		return e.connect()
	}, "model reconnect"
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"clients: ok ", "restart: ok ", "node: ok login 0: ", "reconnect: ok node=default ", "probe: ok\n"}
	at := 0
	for _, w := range order {
		i := strings.Index(out[at:], w)
		if i < 0 {
			t.Fatalf("no %q after offset %d:\n%s", w, at, out)
		}
		at += i
	}
}

func TestNodeUsage(t *testing.T) {
	for _, args := range [][]string{
		{"-checks", "node", "-transport", "nats"},      // no -set-login
		{"-checks", "clients"},                         // direct
		{"-checks", "restart", "-transport", "direct"}, // direct
		{"-checks", "node", "-transport", "nats", "-set-login", "true", "-node-logins", "0"},     // no change
		{"-checks", "node", "-transport", "nats", "-set-login", "true", "-node-logins", "5,005"}, // 5 -> 5
		{"-checks", "node", "-transport", "nats", "-set-login", "true", "-node-logins", "12,x"},  // not a login
		{"-checks", "node", "-transport", "nats", "-set-login", "true", "-node-logins", "12,,0"}, // empty
	} {
		var out, errb strings.Builder
		if rc := realMain(args, &out, &errb); rc != 2 {
			t.Errorf("%v: exit %d, want 2 (stdout %q stderr %q)", args, rc, out.String(), errb.String())
		}
	}
}

func TestNodeFor(t *testing.T) {
	for in, want := range map[string]string{"0": "default", "000": "default", "424242": "424242", "0042": "42"} {
		if got := nodeFor(in); got != want {
			t.Errorf("nodeFor(%q) = %q, want %q", in, got, want)
		}
	}
}
