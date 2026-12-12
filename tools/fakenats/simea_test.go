package main

// simEA: an in-process stand-in for the compiled EA, so that the scenario
// code itself (its bounds and counts) is tested by `go test`, without
// MetaEditor and a terminal. It models only what scenarios d, i, k and n
// look at (for i also the tick subscriptions, g_subs, on a quote that stands
// still: subscribe_ticks sends the tick when the symbol is new to them). Each field is one behaviour of GoBridge.mq5 / Nats.mqh / Ws.mqh; a
// test changes one field to inject one fault and expects the scenario to
// name it. The timers below are the simulated EA's own clocks (heartbeat,
// PING period, reconnect backoff, how long it keeps a socket), not waits for
// the code under test.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/condrove10/gomql5/tools/fakenats/natsfake"
)

type simEA struct {
	node, user, pass string
	heartbeat        time.Duration // InpHeartbeatMs: hello period, restarted by every hello
	reconnect        func(n int) time.Duration
	// InpReconnectMs: the wait after connection n ends
	errHold     time.Duration // how long the socket stays open after -ERR (EA: at once)
	ping        time.Duration // NATS_PING_MS
	maxPingsOut int           // NATS_MAX_PINGS_OUT
	discover    bool          // answer gomql5.discover with a hello at once
	beatSession bool          // fault: every heartbeat hello names a new session
	onDiscover  discoverSubs  // what gomql5.discover does to the tick subscriptions
	resendTick  bool          // fault: every subscribe_ticks sends the tick, new or not
	rpcFirst    bool          // fault: an rpc already received right behind a discover is served before the discover
	helloMs     int           // heartbeat_ms in the hello (InpHeartbeatMs); -1: key left out (fault)
}

type discoverSubs int

const (
	discoverClears discoverSubs = iota // NatsDiscover: g_subs emptied before the hello
	discoverKeeps                      // fault: the EA before fix F3
	discoverRearms                     // fault: g_subs kept, g_sub_last zeroed: the tick goes out again after the hello
)

// goodEA behaves like the EA, on short clocks.
func goodEA(r *runner) *simEA {
	return &simEA{node: r.cfg.node, user: r.cfg.user, pass: r.cfg.pass, heartbeat: r.cfg.heartbeat,
		reconnect: func(int) time.Duration { return r.cfg.reconnect }, ping: r.cfg.ping,
		maxPingsOut: eaMaxPingsOut, discover: true, helloMs: int(r.cfg.heartbeat.Milliseconds())}
}

// simRunner is a testRunner with short EA clocks.
func simRunner(t *testing.T, id string) *runner {
	r, _ := testRunner(t)
	r.cfg.heartbeat = 200 * time.Millisecond
	r.cfg.reconnect = 300 * time.Millisecond
	r.cfg.ping = 300 * time.Millisecond
	r.cfg.reconnectWait = r.cfg.reconnect + r.cfg.step
	r.cfg.symbol = "EURUSD"
	r.cur = &result{ID: id}
	return r
}

// start connects to the WebSocket port until the test ends, reconnecting
// after each connection like the EA.
func (ea *simEA) start(t *testing.T, addr string) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for n := 1; ctx.Err() == nil; n++ {
			if err := ea.conn(ctx, addr); err != nil && ctx.Err() == nil {
				t.Logf("simEA connection %d: %v", n, err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(ea.reconnect(n)):
			}
		}
	}()
}

func newSession() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// wsConn is the client side of the WebSocket: masked binary frames out,
// server frames in (pings answered).
type wsConn struct {
	nc net.Conn
	br *bufio.Reader
	mu sync.Mutex
}

func (w *wsConn) frame(op byte, p []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := []byte{0x80 | op}
	switch n := len(p); {
	case n <= 125:
		h = append(h, 0x80|byte(n))
	default:
		h = append(h, 0x80|126, byte(n>>8), byte(n))
	}
	mask := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	h = append(h, mask[:]...)
	b := make([]byte, len(p))
	for i := range p {
		b[i] = p[i] ^ mask[i&3]
	}
	_, err := w.nc.Write(append(h, b...))
	return err
}

func (w *wsConn) send(s string) error { return w.frame(natsfake.OpBinary, []byte(s)) }

// op is one server operation: INFO, PING, PONG, -ERR, +OK or MSG.
type op struct {
	name    string
	args    []string
	payload []byte
	more    bool // more bytes were already received behind it (e.g. the same frame)
}

// readOps decodes the server's frames and NATS operations onto ops until the
// connection ends; WebSocket pings are answered here.
func (w *wsConn) readOps(ops chan<- op) {
	defer close(ops)
	var buf []byte
	for {
		f, err := natsfake.ReadFrame(w.br, 1<<20)
		if err != nil {
			return
		}
		switch f.Op {
		case natsfake.OpPing:
			_ = w.frame(natsfake.OpPong, f.Payload)
			continue
		case natsfake.OpClose:
			return
		}
		buf = append(buf, f.Payload...)
		for {
			i := bytes.Index(buf, []byte("\r\n"))
			if i < 0 {
				break
			}
			fields := strings.Fields(string(buf[:i]))
			if len(fields) == 0 {
				buf = buf[i+2:]
				continue
			}
			o := op{name: strings.ToUpper(fields[0]), args: fields[1:]}
			rest := buf[i+2:]
			if o.name == "MSG" {
				n, _ := strconv.Atoi(fields[len(fields)-1])
				if len(rest) < n+2 {
					break // wait for the payload
				}
				o.payload, rest = rest[:n], rest[n+2:]
			}
			buf = rest
			o.more = len(rest) > 0
			ops <- o
		}
	}
}

// conn plays one connection: upgrade, INFO -> CONNECT+PING, PONG -> SUBs and
// hello, then heartbeats, client PINGs, rpc replies and discover, until the
// server ends it, -ERR arrives, or too many PINGs go unanswered.
func (ea *simEA) conn(ctx context.Context, addr string) error {
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer nc.Close()
	go func() { <-ctx.Done(); nc.Close() }()
	fmt.Fprint(nc, "GET / HTTP/1.1\r\nHost: fake\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(nc)
	status, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.Contains(status, " 101 ") {
		return fmt.Errorf("upgrade: %q", status)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		if l == "\r\n" {
			break
		}
	}
	w := &wsConn{nc: nc, br: br}
	ops := make(chan op, 64)
	go w.readOps(ops)

	session := newSession()
	hello := func(s string) string {
		ms := ""
		if ea.helloMs >= 0 {
			ms = `,"heartbeat_ms":` + strconv.Itoa(ea.helloMs)
		}
		h := fmt.Sprintf(`{"type":"hello","proto":1,"ea_version":"0.1.0","login":0,"node":%q,"session":%q,"transport":"nats-ws"%s}`, ea.node, s, ms)
		return fmt.Sprintf("PUB %s %d\r\n%s\r\n", natsfake.HelloSubject(ea.node), len(h), h)
	}
	never := make(<-chan time.Time)
	beat, pingTick := never, never
	var beatTimer *time.Timer
	resetBeat := func() {
		if beatTimer != nil {
			beatTimer.Stop()
		}
		beatTimer = time.NewTimer(ea.heartbeat)
		beat = beatTimer.C
	}
	defer func() {
		if beatTimer != nil {
			beatTimer.Stop()
		}
	}()
	ready, pingsOut, beats := false, 0, 0
	subs := map[string]bool{}
	tick := func(sym string) string {
		ev := fmt.Sprintf(`{"type":"event","event":"tick","data":{"symbol":%q,"time_msc":1700000000000,"bid":1.1,"ask":1.2}}`, sym)
		return fmt.Sprintf("PUB gomql5.%s.evt.tick %d\r\n%s\r\n", ea.node, len(ev), ev)
	}
	serveRPC := func(o op) error {
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
			Symbol string `json:"symbol"`
		}
		_ = json.Unmarshal(o.payload, &req)
		res := fmt.Sprintf(`{"type":"res","id":%d,"ok":true,"result":{"pong":true}}`, req.ID)
		after := "" // PollTicks, in the same timer pass after the reply
		switch req.Method {
		case "subscribe_ticks":
			res = fmt.Sprintf(`{"type":"res","id":%d,"ok":true,"result":true}`, req.ID)
			if !subs[req.Symbol] || ea.resendTick {
				after = tick(req.Symbol)
			}
			subs[req.Symbol] = true
		case "unsubscribe_ticks":
			res = fmt.Sprintf(`{"type":"res","id":%d,"ok":true,"result":true}`, req.ID)
			if req.Symbol == "" {
				clear(subs)
			} else {
				delete(subs, req.Symbol)
			}
		}
		return w.send(fmt.Sprintf("PUB %s %d\r\n%s\r\n", o.args[2], len(res), res) + after)
	}
	isRPC := func(o op) bool { return o.name == "MSG" && o.args[1] == "1" && len(o.args) == 4 }
	for {
		select {
		case <-ctx.Done():
			return nil
		case o, ok := <-ops:
			if !ok {
				return nil // the server ended the connection
			}
			switch o.name {
			case "INFO":
				connect, _ := json.Marshal(map[string]any{"verbose": false, "pedantic": false, "lang": "mql5", "protocol": 1,
					"user": ea.user, "pass": ea.pass, "name": "gomql5-ea-" + ea.node})
				if err := w.send("CONNECT " + string(connect) + "\r\nPING\r\n"); err != nil {
					return err
				}
				pingsOut = 1
				t := time.NewTicker(ea.ping)
				defer t.Stop()
				pingTick = t.C
			case "-ERR":
				select {
				case <-ctx.Done():
				case <-time.After(ea.errHold):
				}
				return nil
			case "PING":
				if err := w.send("PONG\r\n"); err != nil {
					return err
				}
			case "PONG":
				if pingsOut > 0 {
					pingsOut--
				}
				if !ready {
					ready = true
					if err := w.send(fmt.Sprintf("SUB %s 1\r\nSUB %s 2\r\n", natsfake.RPCSubject(ea.node), natsfake.SubjDiscover) + hello(session)); err != nil {
						return err
					}
					resetBeat()
				}
			case "MSG":
				switch {
				case isRPC(o):
					if err := serveRPC(o); err != nil {
						return err
					}
				case o.args[1] == "2" && ea.discover:
					if ea.rpcFirst && o.more {
						// The fault: what was received behind the discover
						// (in one timer pass on the EA) is served first.
						o2, ok := <-ops
						if !ok {
							return nil
						}
						if !isRPC(o2) {
							return fmt.Errorf("simEA rpcFirst: %s behind a discover", o2.name)
						}
						if err := serveRPC(o2); err != nil {
							return err
						}
					}
					after := ""
					switch ea.onDiscover {
					case discoverClears:
						clear(subs)
					case discoverRearms:
						for sym := range subs {
							after += tick(sym)
						}
					}
					if err := w.send(hello(session) + after); err != nil {
						return err
					}
					resetBeat()
				}
			}
		case <-beat:
			beats++
			s := session
			if ea.beatSession {
				s = newSession()
			}
			if err := w.send(hello(s)); err != nil {
				return err
			}
			resetBeat()
		case <-pingTick:
			if !ready {
				continue
			}
			if pingsOut >= ea.maxPingsOut {
				return nil // stale: drop the connection
			}
			if err := w.send("PING\r\n"); err != nil {
				return err
			}
			pingsOut++
		}
	}
}

// simCase runs one scenario against a simEA (fault applied by tweak) and
// checks the outcome: pass when want is "", else an error containing every
// part of want.
func simCase(t *testing.T, id string, sc func(context.Context, *runner) error, tweak func(*runner, *simEA), want ...string) {
	t.Helper()
	r := simRunner(t, id)
	if id == "n" {
		r.cfg.node = "default"
	}
	ea := goodEA(r)
	if tweak != nil {
		tweak(r, ea)
	}
	ea.start(t, r.srv.WSAddr().String())
	err := sc(context.Background(), r)
	if len(want) == 0 {
		if err != nil {
			t.Fatalf("scenario %s failed an EA that keeps the contract: %v", id, err)
		}
		return
	}
	if err == nil {
		t.Fatalf("scenario %s passed an EA with the fault; want an error containing %q", id, want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("scenario %s: got %v, want an error containing %q", id, err, w)
		}
	}
	t.Logf("scenario %s caught the fault: %v", id, err)
}

// d: -ERR 'Authorization Violation' three times. The EA must close within
// `promptly` and wait InpReconnectMs (0.75x to +promptly) between attempts.
func TestScenarioDSim(t *testing.T) {
	t.Parallel()
	t.Run("good", func(t *testing.T) {
		t.Parallel()
		simCase(t, "d", scenarioD, nil)
	})
	t.Run("holds the socket after -ERR", func(t *testing.T) {
		t.Parallel()
		simCase(t, "d", scenarioD, func(_ *runner, ea *simEA) { ea.errHold = promptly + promptly/2 },
			"attempt 1: EA held the connection", "it did not treat the -ERR as fatal")
	})
	t.Run("tight loop", func(t *testing.T) {
		t.Parallel()
		simCase(t, "d", scenarioD, func(_ *runner, ea *simEA) { ea.reconnect = func(int) time.Duration { return 0 } },
			"attempt 2 came", "after attempt 1", "tight reconnect loop")
	})
	t.Run("tight after the last rejection", func(t *testing.T) {
		t.Parallel()
		simCase(t, "d", scenarioD, func(r *runner, ea *simEA) {
			ea.reconnect = func(n int) time.Duration {
				if n == 3 {
					return 0
				}
				return r.cfg.reconnect
			}
		}, "attempt 4 came", "after attempt 3: tight reconnect loop")
	})
	t.Run("backoff too long", func(t *testing.T) {
		t.Parallel()
		simCase(t, "d", scenarioD, func(r *runner, ea *simEA) {
			ea.reconnect = func(int) time.Duration { return r.cfg.reconnect + promptly + promptly/2 }
		}, "attempt 2 came", "not a plain backoff")
	})
}

// k: the server goes silent; the EA PINGs every NATS_PING_MS and drops the
// connection when the next PING is due with NATS_MAX_PINGS_OUT unanswered.
func TestScenarioKSim(t *testing.T) {
	t.Parallel()
	t.Run("good", func(t *testing.T) {
		t.Parallel()
		simCase(t, "k", scenarioK, nil)
	})
	t.Run("one PING too many", func(t *testing.T) {
		t.Parallel()
		simCase(t, "k", scenarioK, func(_ *runner, ea *simEA) { ea.maxPingsOut = eaMaxPingsOut + 1 },
			"4 client PINGs before the EA dropped the connection, want 3")
	})
	t.Run("PING period too long", func(t *testing.T) {
		t.Parallel()
		simCase(t, "k", scenarioK, func(r *runner, ea *simEA) { ea.ping = r.cfg.ping * 3 / 2 },
			"PING 1 came", "want about NATS_PING_MS")
	})
}

// n and i rely on quiet: heartbeat hellos must keep the connection's
// session and come about InpHeartbeatMs apart.
func TestHeartbeatSim(t *testing.T) {
	t.Parallel()
	t.Run("n good", func(t *testing.T) {
		t.Parallel()
		simCase(t, "n", scenarioN, nil)
	})
	t.Run("n new session every heartbeat", func(t *testing.T) {
		t.Parallel()
		simCase(t, "n", scenarioN, func(_ *runner, ea *simEA) { ea.beatSession = true },
			"node 'default' did not stay put", "heartbeat hello names session")
	})
	t.Run("n hello without heartbeat_ms", func(t *testing.T) {
		t.Parallel()
		simCase(t, "n", scenarioN, func(_ *runner, ea *simEA) { ea.helloMs = -1 }, "hello: no heartbeat_ms")
	})
	t.Run("n heartbeat_ms not InpHeartbeatMs", func(t *testing.T) {
		t.Parallel()
		simCase(t, "n", scenarioN, func(r *runner, ea *simEA) { ea.helloMs = int(r.cfg.heartbeat.Milliseconds()) * 3 },
			"hello: heartbeat_ms 600 (want 200, InpHeartbeatMs)")
	})
	t.Run("n heartbeat past Go's timeout", func(t *testing.T) {
		t.Parallel()
		simCase(t, "n", scenarioN, func(r *runner, ea *simEA) { ea.heartbeat = r.cfg.heartbeat*3 + r.cfg.heartbeat/2 },
			"heartbeat hello", "want about InpHeartbeatMs")
	})
	t.Run("i good", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, nil)
	})
	t.Run("i discover ignored, fast heartbeat", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(r *runner, ea *simEA) { ea.discover = false; ea.heartbeat = r.cfg.heartbeat / 8 },
			"discover 1: aligning on a heartbeat", "want about InpHeartbeatMs")
	})
	t.Run("i discover ignored", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(_ *runner, ea *simEA) { ea.discover = false },
			"discover 1: no hello within")
	})
	t.Run("i discover keeps the subscriptions", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(_ *runner, ea *simEA) { ea.onDiscover = discoverKeeps },
			"subscribe_ticks EURUSD after gomql5.discover brought no tick", "the EA kept the subscription made before the discover")
	})
	t.Run("i discover re-sends the old subscriptions", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(_ *runner, ea *simEA) { ea.onDiscover = discoverRearms },
			"after gomql5.discover, before a new subscribe_ticks", "unexpected publish", "evt.tick")
	})
	t.Run("i every subscribe sends a tick", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(_ *runner, ea *simEA) { ea.resendTick = true },
			"control, after a repeated subscribe_ticks EURUSD", "unexpected publish")
	})
	t.Run("i rpc behind a discover served first", func(t *testing.T) {
		t.Parallel()
		simCase(t, "i", scenarioI, func(_ *runner, ea *simEA) { ea.rpcFirst = true },
			"in-flight: subscribe_ticks EURUSD sent right behind gomql5.discover (one write) brought no tick", "the EA served it before the discover's clear")
	})
}
