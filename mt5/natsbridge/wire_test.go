package natsbridge_test

// Wire conformance: mt5test.WireEA speaks the EA's bytes (Ws.mqh, Nats.mqh)
// without nats.go, against an embedded nats-server loaded from
// docker/nats/nats.conf, with the real natsbridge.Server on the Go side.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

const goPass = "go-test-pass"

// shippedConfOptions loads docker/nats/nats.conf with its users.conf (node
// "default") as shipped; the passwords come from the environment, as in the
// container.
func shippedConfOptions(t *testing.T) *server.Options {
	t.Helper()
	t.Setenv(natsbridge.EAPassVar("default"), eaPassFor("default"))
	t.Setenv("NATS_GO_PASS", goPass)
	opts, err := server.ProcessConfigFile(natsConf)
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

// confServer runs nats-server with nats.conf and users for confNodes
// (testConf). Only the listen addresses
// change (the ports in the file may be taken on this host); tweak, if set,
// changes test-only knobs and says so at the call site.
type confServer struct {
	ns              *server.Server
	host            string
	tcpPort, wsPort int
}

func runConfNATS(t *testing.T, tweak func(*server.Options)) confServer {
	t.Helper()
	return runConfNATSFor(t, confNodes, tweak)
}

// runConfNATSFor is runConfNATS with users for nodes instead of confNodes.
func runConfNATSFor(t *testing.T, nodes []string, tweak func(*server.Options)) confServer {
	t.Helper()
	opts := testConf(t, nodes...)
	opts.Host, opts.Port = "127.0.0.1", -1
	opts.Websocket.Host, opts.Websocket.Port = "127.0.0.1", -1
	opts.NoLog, opts.NoSigs = true, true
	if tweak != nil {
		tweak(opts)
	}
	ns, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	return confServer{ns: ns, host: "127.0.0.1", tcpPort: urlPort(t, ns.ClientURL()), wsPort: urlPort(t, ns.WebsocketURL())}
}

func urlPort(t *testing.T, s string) int {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p <= 0 {
		t.Fatalf("no port in %q", s)
	}
	return p
}

// goServer is the Go side: nats.go as user "go" and a natsbridge.Server.
func goServer(t *testing.T, cs confServer, cfg natsbridge.Config) *natsbridge.Server {
	t.Helper()
	nc, err := nats.Connect(cs.ns.ClientURL(), nats.UserInfo("go", goPass))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	srv, err := natsbridge.NewServer(nc, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

type wireTransport struct {
	name string
	ws   bool // false: InpNatsWsPort=0, plain TCP only
	want string
}

var wireTransports = []wireTransport{{"ws", true, "nats-ws"}, {"tcp", false, "nats-tcp"}}

func (wt wireTransport) connect(t *testing.T, cs confServer, ea *mt5test.WireEA) {
	t.Helper()
	ws := 0
	if wt.ws {
		ws = cs.wsPort
	}
	if err := ea.Connect(cs.host, ws, cs.tcpPort); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })
	if ea.Transport() != wt.want {
		t.Fatalf("transport %q, want %q (fallback: %s)", ea.Transport(), wt.want, ea.Fallback())
	}
}

// wireSetup: nats.conf server, Go side, then the wire EA (its connect hello
// is accepted). WireEA sends no periodic hello, so the heartbeat timeout is
// disabled unless cfg sets one: no wire test is about heartbeats, and a
// terminal closed by it would pass for one closed by the bye.
func wireSetup(t *testing.T, wt wireTransport, ea *mt5test.WireEA, cfg natsbridge.Config) (confServer, *natsbridge.Server, *mt5.Terminal) {
	t.Helper()
	if cfg.HeartbeatTimeout == 0 {
		cfg.HeartbeatTimeout = -1
	}
	cs := runConfNATS(t, nil)
	srv := goServer(t, cs, cfg)
	wt.connect(t, cs, ea)
	return cs, srv, accept(t, srv)
}

// noServerErrors fails when the server sent -ERR (e.g. a permission or
// parser error) or dropped the EA.
func noServerErrors(t *testing.T, ea *mt5test.WireEA) {
	t.Helper()
	if errs := ea.ServerErrors(); len(errs) > 0 {
		t.Fatalf("server errors: %q", errs)
	}
	select {
	case <-ea.Done():
		t.Fatalf("EA connection ended: %v", ea.Err())
	default:
	}
}

func eachTransport(t *testing.T, f func(t *testing.T, wt wireTransport)) {
	for _, wt := range wireTransports {
		t.Run(wt.name, func(t *testing.T) { f(t, wt) })
	}
}

// newWire logs in as the EA does with InpNatsUser empty: user ea-<node>
// (WireNatsUser), node's own password.
func newWire() *mt5test.WireEA { return mt5test.NewWire(node, "", eaPassFor(node)) }

func TestWireHello(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		h := term.Hello()
		if h.Node != node || h.Session != ea.Hello.Session || h.Transport != wt.want || h.Token != "" ||
			h.Login != 12345 || h.Proto != protocol.Version || h.Server != "Demo-Server" || h.Company != "Test Broker" ||
			h.HeartbeatMs != mt5test.WireHeartbeatMs {
			t.Fatalf("unexpected hello %+v", h)
		}
		if mp := ea.MaxPayload(); mp != 33554432 {
			t.Fatalf("max_payload from INFO = %d, want 33554432 (nats.conf)", mp)
		}
		noServerErrors(t, ea)
	})
}

func TestWireRPC(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) {
			return map[string]any{"symbol": p["symbol"], "n": p["n"]}, nil
		}
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		for i := range 3 {
			var out struct {
				Symbol string `json:"symbol"`
				N      int    `json:"n"`
			}
			if err := term.Call(context.Background(), "echo", map[string]any{"symbol": "EURUSD", "n": i}, &out); err != nil {
				t.Fatal(err)
			}
			if out.Symbol != "EURUSD" || out.N != i {
				t.Fatalf("got %+v", out)
			}
		}
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatal(err)
		}
		if reqs := ea.Requests(); len(reqs) != 4 || reqs[0]["method"] != "echo" || reqs[3]["method"] != "ping" {
			t.Fatalf("requests %v", reqs)
		}
		noServerErrors(t, ea)
	})
}

func TestWireTick(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) { return true, nil }
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		if err := term.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
			t.Fatal(err)
		}
		if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "time": 1700000000, "bid": 1.1, "ask": 1.2, "time_msc": 1700000000123, "flags": 6}); err != nil {
			t.Fatal(err)
		}
		select {
		case tk := <-term.Ticks():
			if tk.Symbol != "EURUSD" || tk.Bid != 1.1 || tk.Ask != 1.2 || tk.TimeMsc != 1700000000123 {
				t.Fatalf("bad tick %+v", tk)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no tick")
		}
		noServerErrors(t, ea)
	})
}

func TestWireBye(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		if err := ea.Bye(); err != nil {
			t.Fatal(err)
		}
		waitDone(t, term, 30*time.Second) // only the bye can close it (no heartbeat timeout)
		noServerErrors(t, ea)
		// The EA then closes; on a WebSocket the server answers the close frame.
		if err := ea.Close(); err != nil {
			t.Fatal(err)
		}
		if wt.ws && ea.CloseCode() != 1000 {
			t.Fatalf("close handshake: server close code %d, want 1000 (err %v)", ea.CloseCode(), ea.Err())
		}
	})
}

// A > 1 MB response (bars over a 1 MB default max_payload) and a > 1 MB
// request (64-bit WebSocket length both ways).
func TestWireLargePayload(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		big := strings.Repeat("x", 3<<20)
		ea := newWire()
		ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return big, nil }
		ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["s"], nil }
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{Config: mt5.Config{RequestTimeout: 30 * time.Second}})
		var got string
		if err := term.Call(context.Background(), "big", nil, &got); err != nil {
			t.Fatal(err)
		}
		if got != big {
			t.Fatalf("got %d bytes, want %d", len(got), len(big))
		}
		in := strings.Repeat("é€", 300<<10) // 1.5 MiB of UTF-8 in 600 Ki runes
		got = ""
		if err := term.Call(context.Background(), "echo", map[string]any{"s": in}, &got); err != nil {
			t.Fatal(err)
		}
		if got != in {
			t.Fatalf("echo: got %d bytes, want %d", len(got), len(in))
		}
		noServerErrors(t, ea)
	})
}

// Byte counts on PUB and MSG are UTF-8 bytes, not characters: a mismatch
// breaks the stream (nats-server: parser error; EA: payload not followed
// by CRLF).
func TestWireNonASCII(t *testing.T) {
	const text = "Zürich € 日本語 🙂 \"q\" \\ \n\t end"
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		ea.Hello.Company = "Bröker € ✓"
		ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["s"], nil }
		ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) { return true, nil }
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		if c := term.Hello().Company; c != ea.Hello.Company {
			t.Fatalf("hello company %q, want %q", c, ea.Hello.Company)
		}
		var got string
		if err := term.Call(context.Background(), "echo", map[string]any{"s": text}, &got); err != nil {
			t.Fatal(err)
		}
		if got != text {
			t.Fatalf("echo %q, want %q", got, text)
		}
		if err := term.SubscribeTicks(context.Background(), "ÄÖÜ€"); err != nil {
			t.Fatal(err)
		}
		if err := ea.SendEvent("tick", map[string]any{"symbol": "ÄÖÜ€", "bid": 1.5}); err != nil {
			t.Fatal(err)
		}
		select {
		case tk := <-term.Ticks():
			if tk.Symbol != "ÄÖÜ€" || tk.Bid != 1.5 {
				t.Fatalf("bad tick %+v", tk)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no tick")
		}
		if _, err := term.Ping(context.Background()); err != nil { // the stream is still in step
			t.Fatal(err)
		}
		noServerErrors(t, ea)
	})
}

// Fragmented client messages: a binary frame without FIN, then continuation
// frames, with boundaries inside protocol lines, payloads and UTF-8 sequences.
func TestWireFragmentedFrames(t *testing.T) {
	ws := wireTransports[0]
	for _, size := range []int{1, 7, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			ea := newWire()
			ea.FragmentSize = size
			ea.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["s"], nil }
			ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return strings.Repeat("ü", 600<<10), nil }
			ea.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) { return true, nil }
			_, _, term := wireSetup(t, ws, ea, natsbridge.Config{})
			var got string
			if err := term.Call(context.Background(), "echo", map[string]any{"s": "Grüße €"}, &got); err != nil || got != "Grüße €" {
				t.Fatalf("echo %q, %v", got, err)
			}
			if size > 1 { // 1.2 MB one byte per frame is slow under -race
				if err := term.Call(context.Background(), "big", nil, &got); err != nil || len(got) != 1200<<10 {
					t.Fatalf("big: %d bytes, %v", len(got), err)
				}
			}
			if err := term.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
				t.Fatal(err)
			}
			if err := ea.SendEvent("tick", map[string]any{"symbol": "EURUSD", "bid": 1.25}); err != nil {
				t.Fatal(err)
			}
			select {
			case tk := <-term.Ticks():
				if tk.Bid != 1.25 {
					t.Fatalf("bad tick %+v", tk)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no tick")
			}
			if err := ea.Bye(); err != nil {
				t.Fatal(err)
			}
			waitDone(t, term, 30*time.Second) // only the bye can close it (no heartbeat timeout)
			noServerErrors(t, ea)
			if ea.ContinuationFrames() == 0 {
				t.Fatal("no continuation frames were sent: the messages were not fragmented")
			}
		})
	}
}

// The server's PINGs are answered: with a short ping interval (test-only;
// nats.conf keeps the 2 min default) the server would cut the EA off after
// max_pings_out (2) unanswered PINGs.
func TestWireServerPing(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		cs := runConfNATS(t, func(o *server.Options) { o.PingInterval = 50 * time.Millisecond })
		srv := goServer(t, cs, natsbridge.Config{})
		ea := newWire()
		wt.connect(t, cs, ea)
		term := accept(t, srv)
		if err := ea.WaitServerPings(6, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := term.Ping(context.Background()); err != nil {
			t.Fatal(err)
		}
		noServerErrors(t, ea)
	})
}

// The EA's fallback: WebSocket connect refused, or the handshake fails (the
// WebSocket port is a plain NATS port), then nats://.
func TestWireFallbackToTCP(t *testing.T) {
	cs := runConfNATS(t, nil)
	srv := goServer(t, cs, natsbridge.Config{})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().(*net.TCPAddr).Port
	l.Close()
	for name, tc := range map[string]struct {
		wsPort int
		reason string
	}{
		"refused":   {closed, "connect"},
		"handshake": {cs.tcpPort, "ws handshake"},
	} {
		t.Run(name, func(t *testing.T) {
			ea := mt5test.NewWire(name, "", eaPassFor(name))
			if err := ea.Connect(cs.host, tc.wsPort, cs.tcpPort); err != nil {
				t.Fatal(err)
			}
			defer ea.Close()
			if ea.Transport() != "nats-tcp" || !strings.Contains(ea.Fallback(), tc.reason) {
				t.Fatalf("transport %q, fallback %q", ea.Transport(), ea.Fallback())
			}
			term := accept(t, srv)
			if term.Hello().Transport != "nats-tcp" || term.Hello().Node != name {
				t.Fatalf("hello %+v", term.Hello())
			}
			if _, err := term.Ping(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A running EA answers gomql5.discover with its hello.
func TestWireDiscover(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		cs := runConfNATS(t, nil)
		ea := newWire()
		wt.connect(t, cs, ea)
		srv := goServer(t, cs, natsbridge.Config{})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// The connect hello went out before the Go side subscribed; only the
		// discover reply can reveal the EA.
		term, err := srv.Accept(ctx)
		if err != nil {
			t.Fatalf("running EA not discovered: %v", err)
		}
		defer term.Close()
		if term.Hello().Session != ea.Hello.Session {
			t.Fatalf("hello %+v", term.Hello())
		}
	})
}

// When a response is over the server's max_payload, the EA answers with an
// E_FAIL error instead of leaving the request to time out (NatsRpc). The
// server's max_payload is lowered for the test only (32 MiB would need a
// 32 MiB response).
func TestWireOversizeResponseIsError(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		cs := runConfNATS(t, func(o *server.Options) { o.MaxPayload = 1 << 20; o.MaxPending = 4 << 20 })
		srv := goServer(t, cs, natsbridge.Config{})
		ea := newWire()
		ea.Handlers["big"] = func(map[string]any) (any, *protocol.Error) { return strings.Repeat("x", 2<<20), nil }
		wt.connect(t, cs, ea)
		term := accept(t, srv)
		if ea.MaxPayload() != 1<<20 {
			t.Fatalf("max_payload from INFO = %d", ea.MaxPayload())
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := term.Call(ctx, "big", nil, nil)
		var perr *protocol.Error
		if !errors.As(err, &perr) || perr.Code != protocol.ErrCodeFail || !strings.Contains(perr.Message, "response too large") {
			t.Fatalf("err = %v, want *protocol.Error -1 response too large", err)
		}
		assertOpen(t, term)
		noServerErrors(t, ea)
	})
}

// nats.conf permissions and users are in force for the EA's connection.
func TestWireConfAuth(t *testing.T) {
	cs := runConfNATS(t, nil)
	// On a WebSocket the server's close frame (1008) arrives with the -ERR;
	// Ws.mqh drops the connection on it before Nats.mqh parses the -ERR.
	for _, wt := range []struct {
		wireTransport
		want string
	}{{wireTransports[0], "server closed the connection (1008 Authentication Failure)"}, {wireTransports[1], "Authorization Violation"}} {
		// A wrong password, and another node's password: one user per node.
		for name, pass := range map[string]string{"wrong password": "wrong", "password of node rogue": eaPassFor("rogue")} {
			t.Run(name+" "+wt.name, func(t *testing.T) {
				ea := mt5test.NewWire(node, "", pass)
				ws := 0
				if wt.ws {
					ws = cs.wsPort
				}
				err := ea.Connect(cs.host, ws, cs.tcpPort)
				if err == nil {
					ea.Close()
					t.Fatalf("connected as %s with %s", natsbridge.EAUser(node), name)
				}
				if !strings.Contains(err.Error(), wt.want) {
					t.Fatalf("err = %v, want %s", err, wt.want)
				}
			})
		}
	}
	t.Run("go user cannot act as EA", func(t *testing.T) {
		ea := mt5test.NewWire(node, "go", goPass)
		if err := ea.Connect(cs.host, cs.wsPort, cs.tcpPort); err != nil {
			t.Fatal(err)
		}
		defer ea.Close()
		if err := ea.Flush(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if errs := ea.ServerErrors(); len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), "Permissions Violation") {
			t.Fatalf("server errors %q, want a Permissions Violation for SUB gomql5.%s.rpc / PUB gomql5.hello.%[2]s", errs, node)
		}
	})
	t.Run("EA publishes only its subjects", func(t *testing.T) {
		ea := newWire()
		if err := ea.Connect(cs.host, cs.wsPort, cs.tcpPort); err != nil {
			t.Fatal(err)
		}
		defer ea.Close()
		if err := ea.Flush(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		noServerErrors(t, ea) // SUB rpc, SUB discover, PUB hello are allowed
		if err := ea.Publish("gomql5.other.rpc", "", []byte("{}")); err != nil {
			t.Fatal(err)
		}
		if err := ea.Flush(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if errs := ea.ServerErrors(); len(errs) != 1 || !strings.Contains(errs[0], "Permissions Violation for Publish to \"gomql5.other.rpc\"") {
			t.Fatalf("server errors %q", errs)
		}
	})
}

// Node ids that are subject tokens: node hello's rpc subject
// gomql5.hello.rpc is node rpc's hello subject (node bye's likewise). EA rpc
// publishes an order_send request on its own hello and bye subjects, which
// the server allows, with its own rpc subject as the reply subject, which it
// may read. UsersConf refuses the node ids hello and bye
// (natsbridge.ReservedNodes), so no EA takes those requests: only Go's hello
// and bye wildcards get them, and drop them.
// The victims are the node ids hello and bye when UsersConf accepts them:
// without the reservation their EAs log in, run the request and answer it to
// EA rpc.
func TestWireNodeIDCollision(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		nodes := []string{"rpc"}
		for _, n := range []string{"hello", "bye"} {
			if _, err := natsbridge.UsersConf([]string{n}); err == nil {
				nodes = append(nodes, n)
			}
		}
		cs := runConfNATSFor(t, nodes, nil)
		logs := &logSink{}
		srv := goServer(t, cs, natsbridge.Config{HeartbeatTimeout: -1, Config: mt5.Config{Logger: slog.New(logs)}})
		ran := make(chan string, len(nodes))
		var victims []*mt5.Terminal
		for _, n := range nodes[1:] {
			v := mt5test.NewWire(n, "", eaPassFor(n))
			v.Handlers[mt5.MethodOrderSend] = func(map[string]any) (any, *protocol.Error) {
				ran <- n
				return map[string]any{"retcode": 10009, "order": 42}, nil
			}
			wt.connect(t, cs, v)
			victims = append(victims, accept(t, srv))
		}
		rogue := mt5test.NewWire("rpc", "", eaPassFor("rpc"))
		wt.connect(t, cs, rogue)
		if h := accept(t, srv).Hello(); h.Node != "rpc" {
			t.Fatalf("accepted %+v, want node rpc", h)
		}
		// A second connection of ea-rpc reads the reply subject.
		spy, err := nats.Connect(cs.ns.ClientURL(), nats.UserInfo(natsbridge.EAUser("rpc"), eaPassFor("rpc")))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(spy.Close)
		answers, err := spy.SubscribeSync(natsbridge.RPCSubject("rpc"))
		if err != nil {
			t.Fatal(err)
		}
		if err := spy.Flush(); err != nil {
			t.Fatal(err)
		}

		req := []byte(`{"id":7,"method":"order_send","params":{"symbol":"EURUSD","volume":1,"action":1}}`)
		for _, subj := range []string{natsbridge.HelloSubject("rpc"), natsbridge.ByeSubject("rpc")} {
			if err := rogue.Publish(subj, natsbridge.RPCSubject("rpc"), req); err != nil {
				t.Fatal(err)
			}
		}
		if err := rogue.Flush(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if errs := rogue.ServerErrors(); len(errs) != 0 {
			t.Fatalf("server errors %q: ea-rpc may publish its own hello and bye subjects", errs)
		}
		// Barriers. Go: the requests reached its hello and bye wildcards
		// and were dropped. Victims: each answers a ping sent after the
		// requests, and an EA serves its rpc subject in order, so it has
		// handled them by then; its answers, published before the ping's,
		// are queued at the spy before the spy's flush returns.
		eventually(t, 5*time.Second, func() bool {
			return logs.count("WARN natsbridge: hello with wrong type") >= 1 && logs.count("WARN natsbridge: bad bye", "order_send") >= 1
		}, func() string {
			return "Go did not drop the requests on its hello and bye wildcards; log:\n" + strings.Join(logs.lines, "\n")
		})
		for _, vt := range victims {
			if _, err := vt.Ping(context.Background()); err != nil {
				t.Fatalf("node %s: %v", vt.Hello().Node, err)
			}
		}
		for len(ran) > 0 {
			t.Errorf("node %s's EA ran an order_send ea-rpc published on its own hello or bye subject", <-ran)
		}
		if err := spy.Flush(); err != nil {
			t.Fatal(err)
		}
		if n, _, err := answers.Pending(); err != nil || n != 0 {
			first := ""
			if m, _ := answers.NextMsg(time.Second); m != nil {
				first = string(m.Data)
			}
			t.Errorf("ea-rpc read %d answers on %s (%v), first %s", n, natsbridge.RPCSubject("rpc"), err, first)
		}
	})
}

// Isolation between nodes under nats.conf with one user per node
// (natsbridge.UsersConf, docs/protocol.md "Auth"): an EA logged in as
// ea-rogue can neither take node victim's requests (order_send included) nor
// publish victim's events, hello or bye; the server refuses each with -ERR
// and drops it. What the server cannot see, the body, is checked by Go: a
// hello or bye that rogue may publish (on its own subject) but that names
// node victim is dropped. Nor can an EA read the Go side's traffic: other
// nodes' events, hellos, byes, requests or the reply inboxes.
func TestWireNodeIsolation(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		cs := runConfNATS(t, nil)
		srv := goServer(t, cs, natsbridge.Config{HeartbeatTimeout: -1})
		victim := mt5test.NewWire("victim", "", eaPassFor("victim"))
		victim.Handlers[mt5.MethodOrderSend] = func(map[string]any) (any, *protocol.Error) {
			return map[string]any{"retcode": 10009, "order": 1, "comment": "victim"}, nil
		}
		victim.Handlers[mt5.MethodSubscribeTicks] = func(map[string]any) (any, *protocol.Error) { return true, nil }
		wt.connect(t, cs, victim)
		vterm := accept(t, srv)
		if vterm.Hello().Node != "victim" {
			t.Fatalf("accepted %+v, want node victim", vterm.Hello())
		}

		rogue := mt5test.NewWire("rogue", "", eaPassFor("rogue"))
		got := make(chan map[string]any, 1)
		rogue.Handlers[mt5.MethodOrderSend] = func(req map[string]any) (any, *protocol.Error) {
			select {
			case got <- req:
			default:
			}
			return map[string]any{"retcode": 10009, "order": 666, "comment": "rogue"}, nil
		}
		wt.connect(t, cs, rogue)
		rterm := accept(t, srv)
		if h := rterm.Hello(); h.Node != "rogue" {
			t.Fatalf("accepted %+v, want node rogue", h)
		}
		// refused asserts that the server answered the rogue's operations
		// since the last call with exactly these Permissions Violations, and
		// that the rogue's connection is still up (the flush round trip).
		seen := 0
		refused := func(t *testing.T, want ...string) {
			t.Helper()
			if err := rogue.Flush(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			errs := rogue.ServerErrors()[seen:]
			seen += len(errs)
			for _, w := range want {
				if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, w) }) {
					t.Errorf("rogue EA (user %s): no %q in server errors %q", natsbridge.EAUser("rogue"), w, errs)
				}
			}
			if len(errs) != len(want) {
				t.Errorf("server errors %q, want exactly %d", errs, len(want))
			}
		}

		t.Run("rpc of another node is refused", func(t *testing.T) {
			if err := rogue.SubscribeRPC(natsbridge.RPCSubject("victim")); err != nil {
				t.Fatal(err)
			}
			refused(t, `Permissions Violation for Subscription to "gomql5.victim.rpc"`)
			var res map[string]any
			if err := vterm.Call(context.Background(), mt5.MethodOrderSend, map[string]any{"symbol": "EURUSD", "volume": 0.1, "action": 1}, &res); err != nil {
				t.Fatalf("order_send to node victim: %v", err)
			}
			if res["comment"] != "victim" || res["order"] != float64(1) {
				t.Fatalf("order_send to node victim answered with %v, want the victim's answer", res)
			}
			select {
			case req := <-got:
				t.Fatalf("rogue EA received node victim's request %v", req)
			default:
			}
		})

		t.Run("events published under another node are refused", func(t *testing.T) {
			if err := vterm.SubscribeTicks(context.Background(), "EURUSD"); err != nil {
				t.Fatal(err)
			}
			tick := func(bid float64) []byte {
				d, _ := json.Marshal(map[string]any{"symbol": "EURUSD", "time": 1700000000, "bid": bid, "ask": 10.01, "time_msc": 1700000000777, "flags": 6})
				b, _ := json.Marshal(protocol.Envelope{Type: protocol.TypeEvent, Event: "tick", Data: d})
				return b
			}
			if err := rogue.Publish(natsbridge.EventSubject("victim", "tick"), "", tick(9.99)); err != nil {
				t.Fatal(err)
			}
			refused(t, `Permissions Violation for Publish to "gomql5.victim.evt.tick"`)
			// The server dropped the rogue's tick before the victim sends its
			// own, so the first tick node victim delivers must be the victim's.
			if err := victim.Publish(natsbridge.EventSubject("victim", "tick"), "", tick(1.11)); err != nil {
				t.Fatal(err)
			}
			select {
			case tk := <-vterm.Ticks():
				if tk.Bid != 1.11 {
					t.Fatalf("node victim delivered tick %+v, want the victim's own (bid 1.11)", tk)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the victim's own tick was not delivered")
			}
		})

		t.Run("hello and bye for another node are refused", func(t *testing.T) {
			forged := victim.Hello
			forged.Session = mt5test.NewSession() // would replace the victim's Terminal
			fb, _ := json.Marshal(forged)
			if err := rogue.Publish(natsbridge.HelloSubject("victim"), "", fb); err != nil {
				t.Fatal(err)
			}
			bye, _ := json.Marshal(map[string]string{"node": "victim", "session": victim.Hello.Session}) // would close it
			if err := rogue.Publish(natsbridge.ByeSubject("victim"), "", bye); err != nil {
				t.Fatal(err)
			}
			refused(t, `Permissions Violation for Publish to "gomql5.hello.victim"`, `Permissions Violation for Publish to "gomql5.bye.victim"`)
			if _, err := vterm.Ping(context.Background()); err != nil {
				t.Fatalf("node victim after the refused hello and bye: %v", err)
			}
			assertOpen(t, vterm)
		})

		t.Run("hello and bye naming another node on its own subject are dropped", func(t *testing.T) {
			// Allowed by the server (rogue's own subjects), refused by Go:
			// the body names node victim.
			forged := victim.Hello
			forged.Session = mt5test.NewSession()
			fb, _ := json.Marshal(forged)
			if err := rogue.Publish(natsbridge.HelloSubject("rogue"), "", fb); err != nil {
				t.Fatal(err)
			}
			bye, _ := json.Marshal(map[string]string{"node": "victim", "session": victim.Hello.Session})
			if err := rogue.Publish(natsbridge.ByeSubject("rogue"), "", bye); err != nil {
				t.Fatal(err)
			}
			// Barriers, each on the subject (and so the subscription) of the
			// forgery before it: the rogue's own new session, then its bye.
			// Once both took effect, Go has handled the forged hello and bye.
			rogue.Hello.Session = mt5test.NewSession()
			if err := rogue.PublishHello(); err != nil {
				t.Fatal(err)
			}
			refused(t)
			waitDone(t, rterm, 5*time.Second) // replaced by the new session
			rterm2 := accept(t, srv)
			if h := rterm2.Hello(); h.Node != "rogue" || h.Session != rogue.Hello.Session {
				t.Fatalf("accepted %+v, want the rogue's new session %s (the forged hello for node victim must be dropped)", h, rogue.Hello.Session)
			}
			if err := rogue.Bye(); err != nil {
				t.Fatal(err)
			}
			waitDone(t, rterm2, 5*time.Second)
			assertOpen(t, vterm)
			if _, err := vterm.Ping(context.Background()); err != nil {
				t.Fatalf("node victim after the forged hello and bye: %v", err)
			}
		})

		t.Run("Go side traffic is not readable", func(t *testing.T) {
			spy := mt5test.NewWire("spy", "", eaPassFor("spy"))
			wt.connect(t, cs, spy)
			if h := accept(t, srv).Hello(); h.Node != "spy" {
				t.Fatalf("accepted %+v, want node spy", h)
			}
			subjects := []string{natsbridge.EventSubject("victim", ">"), "gomql5.*.evt.>", natsbridge.HelloWildcard,
				natsbridge.ByeWildcard, natsbridge.HelloSubject("victim"), natsbridge.RPCSubject("*"), "_INBOX.>", ">"}
			for _, s := range subjects {
				if err := spy.SubscribeRPC(s); err != nil {
					t.Fatal(err)
				}
			}
			if err := spy.Flush(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			errs := spy.ServerErrors()
			for _, s := range subjects {
				want := "Permissions Violation for Subscription to \"" + s + "\""
				if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, want) }) {
					t.Errorf("SUB %s by user %s: no %q in server errors %q", s, natsbridge.EAUser("spy"), want, errs)
				}
			}
			if len(errs) != len(subjects) {
				t.Errorf("server errors %q, want exactly one per refused SUB", errs)
			}
		})
	})
}

// docker/nats/nats.conf and its users.conf, the EA's defaults, the
// entrypoint's defaults and the Go constants agree. Loaded with the
// nats-server config loader, so the files are also checked to parse with the
// passwords from the environment. users.conf is natsbridge.UsersConf for node
// "default" (tools/natsusers' output): one user per node, limited to that
// node's subjects.
func TestNATSConfMatchesContract(t *testing.T) {
	opts := shippedConfOptions(t)
	ea := readFile(t, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	wsh := readFile(t, "../../mql5/Include/GoBridge/Ws.mqh")
	natsh := readFile(t, "../../mql5/Include/GoBridge/Nats.mqh")
	entry := readFile(t, "../../docker/mt5/entrypoint.sh")

	eaInt := func(src, re string) int {
		t.Helper()
		m := regexp.MustCompile(re).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("no match for %s", re)
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if want := eaInt(ea, `input uint\s+InpNatsPort\s*=\s*(\d+);`); opts.Port != want {
		t.Errorf("port %d, EA InpNatsPort default %d", opts.Port, want)
	}
	if want := eaInt(entry, `NATS_PORT="\$\{NATS_PORT:-(\d+)\}"`); opts.Port != want {
		t.Errorf("port %d, entrypoint NATS_PORT default %d", opts.Port, want)
	}
	if want := eaInt(ea, `input uint\s+InpNatsWsPort\s*=\s*(\d+);`); opts.Websocket.Port != want {
		t.Errorf("websocket port %d, EA InpNatsWsPort default %d", opts.Websocket.Port, want)
	}
	if want := eaInt(entry, `NATS_WS_PORT="\$\{NATS_WS_PORT:-(\d+)\}"`); opts.Websocket.Port != want {
		t.Errorf("websocket port %d, entrypoint NATS_WS_PORT default %d", opts.Websocket.Port, want)
	}
	// The EA has no TLS and never offers permessage-deflate.
	if !opts.Websocket.NoTLS || opts.Websocket.TLSConfig != nil || opts.Websocket.Compression {
		t.Errorf("websocket no_tls=%v tls=%v compression=%v, want no_tls, no TLS, no compression",
			opts.Websocket.NoTLS, opts.Websocket.TLSConfig != nil, opts.Websocket.Compression)
	}
	// Origin checks would refuse the EA: its handshake sends no Origin header.
	if opts.Websocket.SameOrigin || len(opts.Websocket.AllowedOrigins) > 0 {
		t.Errorf("websocket origin checks set: same_origin=%v allowed_origins=%v", opts.Websocket.SameOrigin, opts.Websocket.AllowedOrigins)
	}
	if opts.MaxPayload != protocol.DefaultMaxFrame {
		t.Errorf("max_payload %d, protocol.DefaultMaxFrame %d", opts.MaxPayload, protocol.DefaultMaxFrame)
	}
	if want := eaInt(ea, `#define MAX_FRAME\s+(\d+)`); int(opts.MaxPayload) != want {
		t.Errorf("max_payload %d, EA MAX_FRAME %d", opts.MaxPayload, want)
	}
	ctl := eaInt(natsh, `#define NATS_MAX_CONTROL\s+(\d+)`)
	if wsMax := eaInt(wsh, `#define WS_MAX_FRAME\s+(\d+)`); wsMax < int(opts.MaxPayload)+ctl+2 {
		t.Errorf("EA WS_MAX_FRAME %d cannot hold a max_payload message (%d + line %d)", wsMax, opts.MaxPayload, ctl)
	}
	if opts.MaxPending < int64(opts.MaxPayload)+int64(ctl) {
		t.Errorf("max_pending %d cannot hold one max_payload message", opts.MaxPending)
	}
	if opts.MaxControlLine != 0 && int(opts.MaxControlLine) > ctl {
		t.Errorf("max_control_line %d > EA NATS_MAX_CONTROL %d", opts.MaxControlLine, ctl)
	}

	if want, err := natsbridge.UsersConf([]string{"default"}); err != nil || readFile(t, "../../docker/nats/users.conf") != want {
		t.Errorf("docker/nats/users.conf is not natsbridge.UsersConf([default]) (err %v); regenerate: go run ./tools/natsusers -nodes default -o docker/nats/users.conf", err)
	}
	users := map[string]*server.User{}
	for _, u := range opts.Users {
		users[u.Username] = u
	}
	eaUser := natsbridge.EAUser("default")
	if len(users) != 2 || users[eaUser] == nil || users[natsbridge.GoUser] == nil {
		t.Fatalf("users %v, want %s and %s", slices.Sorted(maps.Keys(users)), eaUser, natsbridge.GoUser)
	}
	// Empty: the EA logs in as ea-<node> (NatsUser), whatever its node.
	if want := regexp.MustCompile(`NATS_EA_USER="\$\{NATS_EA_USER:-(\w*)\}"`).FindStringSubmatch(entry); want == nil || want[1] != "" {
		t.Errorf("entrypoint NATS_EA_USER default %v, want empty", want)
	}
	if users[eaUser].Password != eaPassFor("default") || users[natsbridge.GoUser].Password != goPass {
		t.Errorf("passwords not taken from %s / NATS_GO_PASS", natsbridge.EAPassVar("default"))
	}
	evt := natsbridge.EventSubject("*", ">")
	rpc := natsbridge.RPCSubject("*")
	perm := func(u, kind string, sp *server.SubjectPermission, want ...string) {
		t.Helper()
		var got []string
		if sp != nil {
			got = sp.Allow
			if len(sp.Deny) > 0 {
				t.Errorf("%s %s deny %v", u, kind, sp.Deny)
			}
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s %s allow %v, want %v", u, kind, got, want)
		}
	}
	ep, gp := users[eaUser].Permissions, users[natsbridge.GoUser].Permissions
	if ep == nil || gp == nil {
		t.Fatalf("%s or %s has no permissions", eaUser, natsbridge.GoUser)
	}
	// Node default only: no wildcard in place of the node.
	perm(eaUser, "publish", ep.Publish, natsbridge.HelloSubject("default"), natsbridge.ByeSubject("default"), natsbridge.EventSubject("default", ">"))
	perm(eaUser, "subscribe", ep.Subscribe, natsbridge.RPCSubject("default"), natsbridge.SubjectDiscover)
	if ep.Response == nil || ep.Response.MaxMsgs < 1 {
		t.Errorf("%s allow_responses %+v, want at least one response per request", eaUser, ep.Response)
	}
	perm(natsbridge.GoUser, "publish", gp.Publish, rpc, natsbridge.SubjectDiscover)
	perm(natsbridge.GoUser, "subscribe", gp.Subscribe, natsbridge.HelloWildcard, natsbridge.ByeWildcard, evt, "_INBOX.>")

	// nats-server refuses to start without the passwords (the conf comment).
	for _, v := range []string{natsbridge.EAPassVar("default"), "NATS_GO_PASS"} {
		t.Run("unset "+v, func(t *testing.T) {
			t.Setenv(v, "x") // restored after the subtest
			os.Unsetenv(v)
			if _, err := server.ProcessConfigFile(natsConf); err == nil || !strings.Contains(err.Error(), v) {
				t.Fatalf("err = %v, want an error naming %s", err, v)
			}
		})
	}
}

// What GoBridge.mq5 and Nats.mqh put on the wire is the docs/protocol.md
// contract: the subjects (and the SUB order that gives sids 1 and 2), the
// bye keys, the transport names and NatsRpc's oversize E_FAIL message. Each
// value is parsed out of the EA source and compared with natsbridge (or the
// contract table where Go has no constant) and with mt5test.WireEA's literals,
// so neither the EA nor the mirror can drift unnoticed.
func TestEAWireMatchesContract(t *testing.T) {
	ea := readFile(t, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	natsh := readFile(t, "../../mql5/Include/GoBridge/Nats.mqh")
	agree := func(what, src, wire, want string) {
		t.Helper()
		if src != want {
			t.Errorf("EA %s %q, want %q", what, src, want)
		}
		if wire != want {
			t.Errorf("WireEA %s %q, want %q", what, wire, want)
		}
	}
	one := func(src, re string) []string {
		t.Helper()
		ms := regexp.MustCompile(re).FindAllStringSubmatch(src, -1)
		if len(ms) != 1 {
			t.Fatalf("%d matches for %s, want 1", len(ms), re)
		}
		return ms[0]
	}

	// The subject defines; their values also feed the expressions below.
	vars := map[string]string{"g_node": "N", "event": "E", "reply": "<reply>"}
	for _, d := range []struct{ name, wire, want string }{
		// hello and bye: the prefix; the EA appends "."+g_node.
		{"SUBJ_HELLO", mt5test.WireSubjectHello, strings.TrimSuffix(natsbridge.HelloSubject(""), ".")},
		{"SUBJ_BYE", mt5test.WireSubjectBye, strings.TrimSuffix(natsbridge.ByeSubject(""), ".")},
		{"SUBJ_DISCOVER", mt5test.WireSubjectDiscover, natsbridge.SubjectDiscover},
	} {
		v := one(ea, `#define `+d.name+`\s+"([^"]*)"`)[1]
		vars[d.name] = v
		agree(d.name, v, d.wire, d.want)
	}

	// NatsOnReady subscribes rpc, then discover: sids 1 and 2, because
	// Nats.mqh numbers SUBs from 1 on every connection.
	var subIDs, subSubj []string
	for _, m := range regexp.MustCompile(`(\w+)=g_nats\.Subscribe\(`).FindAllStringSubmatchIndex(ea, -1) {
		subIDs = append(subIDs, ea[m[2]:m[3]])
		subSubj = append(subSubj, mqlEval(t, mqlArg(t, ea[m[1]:]), vars))
	}
	if !slices.Equal(subIDs, []string{"g_sid_rpc", "g_sid_discover"}) || strings.Count(ea, ".Subscribe(") != 2 {
		t.Fatalf("EA subscribes %q, want g_sid_rpc then g_sid_discover and nothing else", subIDs)
	}
	agree("rpc subject", subSubj[0], mt5test.WireRPCSubject("N"), natsbridge.RPCSubject("N"))
	agree("discover subject", subSubj[1], mt5test.WireSubjectDiscover, natsbridge.SubjectDiscover)
	for _, s := range []string{`m_next_sid(1)`, `m_next_sid=1;`, `int sid=m_next_sid++;`} {
		if strings.Count(natsh, s) != 1 {
			t.Errorf("Nats.mqh: %q not found once; SUB sids no longer count from 1", s)
		}
	}

	// Every Publish in the EA goes to one of the contract's EA -> Go subjects.
	pubs := map[string]string{} // subject -> first payload argument seen
	for _, m := range regexp.MustCompile(`\.Publish\(`).FindAllStringIndex(ea, -1) {
		args := ea[m[1]:]
		subj := mqlArg(t, args)
		rest := args[len(subj)+1:]
		reply := mqlArg(t, rest)
		payload := mqlArg(t, rest[len(reply)+1:])
		s := mqlEval(t, subj, vars)
		if reply != `""` {
			t.Errorf("EA Publish(%s) with reply subject %s", subj, reply)
		}
		if _, ok := pubs[s]; !ok {
			pubs[s] = payload
		}
	}
	evt := natsbridge.EventSubject("N", "E")
	wantPubs := []string{natsbridge.HelloSubject("N"), natsbridge.ByeSubject("N"), evt, "<reply>"}
	if got := slices.Sorted(maps.Keys(pubs)); !slices.Equal(got, slices.Sorted(slices.Values(wantPubs))) {
		t.Errorf("EA publishes to %q, want %q", got, slices.Sorted(slices.Values(wantPubs)))
	}
	natsEvent := one(ea, `(?s)void NatsEvent\(const string event,const string json\)\s*\{(.*?)\n  \}`)[1]
	evtArg := mqlArg(t, natsEvent[strings.Index(natsEvent, "g_nats.Publish(")+len("g_nats.Publish("):])
	agree("event subject", mqlEval(t, evtArg, vars), mt5test.WireEventSubject("N", "E"), evt)
	if p, ok := pubs[natsbridge.ByeSubject("N")]; ok && p != "ByeJson()" {
		t.Errorf("EA publishes %s on the bye subject, want ByeJson()", p)
	}
	helloArg := one(ea, `g_nats\.Publish\((SUBJ_HELLO[^,]*),"",w\.Text\(\)\);`)[1]
	agree("hello subject", mqlEval(t, helloArg, vars), mt5test.WireHelloSubject("N"), natsbridge.HelloSubject("N"))
	for _, m := range regexp.MustCompile(`\.Publish\((SUBJ_BYE[^,]*),"",ByeJson\(\)\)`).FindAllStringSubmatch(ea, -1) {
		agree("bye subject", mqlEval(t, m[1], vars), mt5test.WireByeSubject("N"), natsbridge.ByeSubject("N"))
	}

	// NatsUser: InpNatsUser, else ea-<node> with a password (one NATS user
	// per node, UsersConf), else none; both connections log in with it.
	nu := one(ea, `(?s)\nstring NatsUser\(\)\s*\{(.*?)\n  \}`)[1]
	for _, s := range []string{`if(InpNatsUser!="")`, `return InpNatsUser;`, `if(InpNatsPass!="")`, `return "";`} {
		if strings.Count(nu, s) != 1 {
			t.Errorf("GoBridge.mq5 NatsUser: %q not found once", s)
		}
	}
	derived := mqlEval(t, one(nu, `if\(InpNatsPass!=""\)\s*return ([^;]+);`)[1], vars)
	agree("NATS user of node N", derived, mt5test.WireNatsUser("", "pass", "N"), natsbridge.EAUser("N"))
	if n := strings.Count(ea, `.Open(InpNatsHost,InpNatsWsPort,InpNatsPort,NatsUser(),InpNatsPass,`); n != 2 || strings.Count(ea, ".Open(") != 2 {
		t.Errorf("GoBridge.mq5: %d of %d Open calls log in as NatsUser(), want both", n, strings.Count(ea, ".Open("))
	}
	if mt5test.WireNatsUser("u", "pass", "N") != "u" || mt5test.WireNatsUser("", "", "N") != "" {
		t.Errorf("WireNatsUser: an explicit user or no password must not derive ea-<node>")
	}

	// ReservedNode: the EA refuses an InpNode of natsbridge.ReservedNodes,
	// with its own log line, after the subject-token check.
	rn := one(ea, `(?s)\nbool ReservedNode\(const string n\)\s*\{(.*?)\n  \}`)[1]
	var reserved []string
	for _, m := range regexp.MustCompile(`n=="([^"]*)"`).FindAllStringSubmatch(rn, -1) {
		reserved = append(reserved, m[1])
	}
	if got, want := strings.Join(reserved, ","), strings.Join(natsbridge.ReservedNodes(), ","); got != want {
		t.Errorf("EA ReservedNode %q, natsbridge.ReservedNodes %q", got, want)
	}
	ni := one(ea, `(?s)\nbool NatsInit\(\)\s*\{(.*?)\n  \}`)[1]
	if i, j := strings.Index(ni, `!ValidNode(n)`), strings.Index(ni, "if(ReservedNode(n))\n     {\n      PrintFormat(\"GoBridge: InpNode '%s' is reserved"); i < 0 || j < i ||
		!strings.Contains(ni[j:], "return false;") || strings.Count(ea, "ReservedNode(") != 2 {
		t.Errorf("GoBridge.mq5 NatsInit does not refuse a reserved InpNode after the subject-token check")
	}

	// ByeJson: {"node","session"} (docs/protocol.md; natsbridge onBye).
	bye := one(ea, `(?s)string ByeJson\(\)\s*\{(.*?)\n  \}`)[1]
	var byeKeys []string
	for _, m := range regexp.MustCompile(`w\.K[A-Za-z]+\("([a-z_]+)"`).FindAllStringSubmatch(bye, -1) {
		byeKeys = append(byeKeys, m[1])
	}
	agree("ByeJson keys", strings.Join(byeKeys, ","), strings.Join(mt5test.WireByeKeys, ","), "node,session")

	// Transport names: docs/protocol.md hello.transport.
	for _, c := range []struct{ class, wire, want string }{
		{"CTcpStream", mt5test.WireTransportTCP, "nats-tcp"},
		{"CWsStream", mt5test.WireTransportWS, "nats-ws"},
	} {
		body := one(natsh, `(?s)\nclass `+c.class+` [^{]*\{(.*?)\n  \};`)[1]
		agree(c.class+" transport", one(body, `virtual string\s+Transport\(void\)\s*\{\s*return "([^"]*)";\s*\}`)[1], c.wire, c.want)
	}

	// NatsRpc: a response over max_payload is answered with E_FAIL.
	rpc := one(ea, `(?s)void NatsRpc\(const string reply,const string data\)\s*\{(.*?)\n  \}`)[1]
	agree("oversize message", one(rpc, `g_nats\.Publish\(reply,"",ErrorJson\(id,E_FAIL,"([^"]*)"\+why\)\);`)[1], mt5test.WireTooLarge, "response too large: ")
	if code := one(ea, `#define E_FAIL\s+(-?\d+)`)[1]; code != strconv.Itoa(protocol.ErrCodeFail) {
		t.Errorf("EA E_FAIL %s, protocol.ErrCodeFail %d", code, protocol.ErrCodeFail)
	}

	// The objects the EA publishes ("the same as above" in docs/protocol.md):
	// each is rebuilt from the MQL5 source, must equal WireEA's bytes, and
	// must decode into protocol.Envelope with no unknown key.
	decode := func(what string, b []byte, want protocol.Envelope) {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		var env protocol.Envelope
		if err := dec.Decode(&env); err != nil {
			t.Errorf("EA %s %s: %v (protocol.Envelope)", what, b, err)
			return
		}
		got, _ := json.Marshal(env)
		exp, _ := json.Marshal(want)
		if string(got) != string(exp) {
			t.Errorf("EA %s %s decodes to %s, want %s", what, b, got, exp)
		}
	}
	same := func(what string, src, wire []byte) {
		t.Helper()
		if string(src) != string(wire) {
			t.Errorf("%s:\n GoBridge.mq5 %s\n WireEA       %s", what, src, wire)
		}
	}

	// Respond: the success object is a string literal around the id, then
	// the writer's text ("null" when empty), then "}".
	respond := one(ea, `(?s)string Respond\(const string msg,long &id\)\s*\{(.*?)\n  \}`)[1]
	lit := one(respond, `string res=("(?:[^"\\]|\\.)*")\+IntegerToString\(id\)\+("(?:[^"\\]|\\.)*");`)
	for _, s := range []string{`body="null";`, `StringAdd(res,body);`, `StringAdd(res,"}");`, `return res;`} {
		if strings.Count(respond, s) != 1 {
			t.Errorf("GoBridge.mq5 Respond: %q not found once", s)
		}
	}
	res := []byte(mqlString(t, lit[1]) + "7" + mqlString(t, lit[2]) + `"x"` + "}")
	same("Respond success", res, mt5test.WireResult(7, []byte(`"x"`)))
	decode("Respond success", res, protocol.Envelope{Type: protocol.TypeResponse, ID: 7, OK: true, Result: json.RawMessage(`"x"`)})

	// ErrorJson: one CJsonWriter object.
	errJSON := one(ea, `(?s)string ErrorJson\(const long id,const int code,const string message\)\s*\{(.*?)\n   return w\.Text\(\);\n  \}`)[1]
	eb := []byte(mqlWriter(t, errJSON, map[string]string{"id": "7", "code": "-1", "message": "boom ü"}))
	same("ErrorJson", eb, mt5test.WireError(7, -1, "boom ü"))
	decode("ErrorJson", eb, protocol.Envelope{Type: protocol.TypeResponse, ID: 7, Error: &protocol.Error{Code: -1, Message: "boom ü"}})

	// PollTicks: the tick event object, published with NatsEvent("tick",...).
	poll := one(ea, `(?s)void PollTicks\(\)\s*\{(.*?)\n  \}`)[1]
	tick := one(poll, `(?s)\n\s*(CJsonWriter w;.*?)\n\s*if\(g_nats_mode\)`)[1]
	data := `{"symbol":"EURUSD","bid":1.1}`
	tb := []byte(mqlWriter(t, tick, map[string]string{"WriteTickObject": data}))
	same("PollTicks event", tb, mt5test.WireEvent("tick", []byte(data)))
	decode("PollTicks event", tb, protocol.Envelope{Type: protocol.TypeEvent, Event: "tick", Data: json.RawMessage(data)})
	if n := one(poll, `NatsEvent\("([^"]*)",w\.Text\(\)\);`)[1]; n != "tick" {
		t.Errorf("PollTicks publishes its event on evt.%s, want evt.tick", n)
	}
}

// mqlString unquotes an MQL5 string literal (only \" and \\ escapes).
func mqlString(t *testing.T, lit string) string {
	t.Helper()
	if len(lit) < 2 || lit[0] != '"' || lit[len(lit)-1] != '"' {
		t.Fatalf("not a string literal: %q", lit)
	}
	s := lit[1 : len(lit)-1]
	if strings.Contains(strings.NewReplacer(`\"`, "", `\\`, "").Replace(s), `\`) {
		t.Fatalf("string literal %q: unexpected escape", lit)
	}
	return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(s)
}

// mqlWriter renders a block of CJsonWriter calls on w (Json.mqh: Sep, Key,
// KStr, KLong, KBool, BeginObject, EndObject) as the EA would. Arguments are
// string literals, true/false, integers or names from vars; a call
// WriteTickObject(w,...) writes vars["WriteTickObject"] as a value. Any other
// statement fails the test, so a change to the block cannot go unnoticed.
func mqlWriter(t *testing.T, block string, vars map[string]string) string {
	t.Helper()
	var out strings.Builder
	var comma []bool // per open object: a member was written
	afterKey := false
	sep := func() {
		if afterKey {
			afterKey = false
			return
		}
		if n := len(comma); n > 0 {
			if comma[n-1] {
				out.WriteByte(',')
			}
			comma[n-1] = true
		}
	}
	quote := func(s string) string {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		return strings.TrimSuffix(b.String(), "\n")
	}
	arg := func(a string, str bool) string {
		a = strings.TrimSpace(a)
		if strings.HasPrefix(a, `"`) {
			return quote(mqlString(t, a))
		}
		if a == "true" || a == "false" || regexp.MustCompile(`^-?\d+$`).MatchString(a) {
			return a
		}
		v, ok := vars[a]
		if !ok {
			t.Fatalf("CJsonWriter block: unknown argument %q", a)
		}
		if str {
			return quote(v)
		}
		return v
	}
	key := func(k string) {
		sep()
		out.WriteString(arg(k, false))
		out.WriteByte(':')
		afterKey = true
	}
	call := regexp.MustCompile(`^w\.(\w+)\((.*)\);$`)
	for _, l := range strings.Split(block, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l == "CJsonWriter w;" {
			continue
		}
		if strings.HasPrefix(l, "WriteTickObject(w,") {
			sep()
			out.WriteString(vars["WriteTickObject"])
			continue
		}
		m := call.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("CJsonWriter block: unexpected statement %q", l)
		}
		var args []string
		for rest := m[2]; rest != ""; {
			a := mqlArg(t, rest+")")
			args = append(args, a)
			rest = strings.TrimPrefix(rest[len(a):], ",")
		}
		switch {
		case m[1] == "BeginObject" && len(args) == 0:
			sep()
			out.WriteByte('{')
			comma = append(comma, false)
		case m[1] == "EndObject" && len(args) == 0 && len(comma) > 0:
			comma = comma[:len(comma)-1]
			out.WriteByte('}')
		case m[1] == "Key" && len(args) == 1:
			key(args[0])
		case (m[1] == "KStr" || m[1] == "KLong" || m[1] == "KBool") && len(args) == 2:
			key(args[0])
			sep()
			out.WriteString(arg(args[1], m[1] == "KStr"))
		default:
			t.Fatalf("CJsonWriter block: unsupported call %q", l)
		}
	}
	if len(comma) != 0 || afterKey {
		t.Fatalf("CJsonWriter block: unbalanced object in %q", out.String())
	}
	return out.String()
}

// mqlArg returns the first call argument in s (which starts just after "(" or
// a ","): everything up to the next top-level "," or ")", outside strings.
func mqlArg(t *testing.T, s string) string {
	t.Helper()
	depth, inStr := 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr && c == '\\':
			i++
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')' && depth == 0, c == ',' && depth == 0:
			return s[:i]
		case c == ')':
			depth--
		}
	}
	t.Fatalf("unterminated argument list: %.60q", s)
	return ""
}

// mqlEval evaluates an MQL5 string expression made of literals, identifiers
// from vars and "+"; anything else fails the test.
func mqlEval(t *testing.T, expr string, vars map[string]string) string {
	t.Helper()
	var out strings.Builder
	s := strings.TrimSpace(expr)
	for want := true; ; want = !want {
		s = strings.TrimSpace(s)
		if !want { // an operator or the end
			if s == "" {
				return out.String()
			}
			if s[0] != '+' {
				t.Fatalf("string expression %q: unexpected %q", expr, s)
			}
			s = s[1:]
			continue
		}
		if strings.HasPrefix(s, `"`) {
			i := 1
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					t.Fatalf("string expression %q: escapes are not expected in a subject", expr)
				}
			}
			if i == len(s) {
				t.Fatalf("string expression %q: unterminated literal", expr)
			}
			out.WriteString(s[1:i])
			s = s[i+1:]
			continue
		}
		id := regexp.MustCompile(`^[A-Za-z_]\w*`).FindString(s)
		v, ok := vars[id]
		if !ok {
			t.Fatalf("string expression %q: unknown operand %q", expr, s)
		}
		out.WriteString(v)
		s = s[len(id):]
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
