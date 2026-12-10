package natsbridge_test

// Wire conformance: mt5test.WireEA speaks the EA's bytes (Ws.mqh, Nats.mqh)
// without nats.go, against an embedded nats-server loaded from
// docker/nats/nats.conf, with the real natsbridge.Server on the Go side.

import (
	"context"
	"errors"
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

const (
	natsConf = "../../docker/nats/nats.conf"
	eaPass   = "ea-test-pass"
	goPass   = "go-test-pass"
)

// confOptions loads docker/nats/nats.conf with the nats-server config loader;
// the passwords come from the environment, as in the container.
func confOptions(t *testing.T) *server.Options {
	t.Helper()
	t.Setenv("NATS_EA_PASS", eaPass)
	t.Setenv("NATS_GO_PASS", goPass)
	opts, err := server.ProcessConfigFile(natsConf)
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

// confServer runs nats-server with nats.conf. Only the listen addresses
// change (the ports in the file may be taken on this host); tweak, if set,
// changes test-only knobs and says so at the call site.
type confServer struct {
	ns              *server.Server
	host            string
	tcpPort, wsPort int
}

func runConfNATS(t *testing.T, tweak func(*server.Options)) confServer {
	t.Helper()
	opts := confOptions(t)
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

// wireSetup: nats.conf server, Go side, then the wire EA (its connect hello is accepted).
func wireSetup(t *testing.T, wt wireTransport, ea *mt5test.WireEA, cfg natsbridge.Config) (confServer, *natsbridge.Server, *mt5.Terminal) {
	t.Helper()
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

func newWire() *mt5test.WireEA { return mt5test.NewWire(node, "ea", eaPass) }

func TestWireHello(t *testing.T) {
	eachTransport(t, func(t *testing.T, wt wireTransport) {
		ea := newWire()
		_, _, term := wireSetup(t, wt, ea, natsbridge.Config{})
		h := term.Hello()
		if h.Node != node || h.Session != ea.Hello.Session || h.Transport != wt.want || h.Token != "" ||
			h.Login != 12345 || h.Proto != protocol.Version || h.Server != "Demo-Server" || h.Company != "Test Broker" {
			t.Fatalf("unexpected hello %+v", h)
		}
		if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(h.Session) {
			t.Fatalf("session %q is not 32 hex digits", h.Session)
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
		waitDone(t, term, 5*time.Second)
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
			waitDone(t, term, 5*time.Second)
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
			ea := mt5test.NewWire(name, "ea", eaPass)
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
		t.Run("wrong password "+wt.name, func(t *testing.T) {
			ea := mt5test.NewWire(node, "ea", "wrong")
			ws := 0
			if wt.ws {
				ws = cs.wsPort
			}
			err := ea.Connect(cs.host, ws, cs.tcpPort)
			if err == nil {
				ea.Close()
				t.Fatal("connected with a wrong password")
			}
			if !strings.Contains(err.Error(), wt.want) {
				t.Fatalf("err = %v, want %s", err, wt.want)
			}
		})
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
			t.Fatalf("server errors %q, want a Permissions Violation for SUB gomql5.%s.rpc / PUB gomql5.hello", errs, node)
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

// docker/nats/nats.conf, the EA's defaults, the entrypoint's defaults and
// the Go constants agree. Loaded with the nats-server config loader, so the
// file is also checked to parse with the passwords from the environment.
func TestNATSConfMatchesContract(t *testing.T) {
	opts := confOptions(t)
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

	users := map[string]*server.User{}
	for _, u := range opts.Users {
		users[u.Username] = u
	}
	if len(users) != 2 || users["ea"] == nil || users["go"] == nil {
		t.Fatalf("users %v, want ea and go", slices.Sorted(maps.Keys(users)))
	}
	if want := regexp.MustCompile(`NATS_EA_USER="\$\{NATS_EA_USER:-(\w+)\}"`).FindStringSubmatch(entry); want == nil || want[1] != "ea" {
		t.Errorf("entrypoint NATS_EA_USER default %v, want ea", want)
	}
	if users["ea"].Password != eaPass || users["go"].Password != goPass {
		t.Errorf("passwords not taken from NATS_EA_PASS / NATS_GO_PASS")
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
	ep, gp := users["ea"].Permissions, users["go"].Permissions
	if ep == nil || gp == nil {
		t.Fatal("ea or go has no permissions")
	}
	perm("ea", "publish", ep.Publish, natsbridge.SubjectHello, natsbridge.SubjectBye, evt)
	perm("ea", "subscribe", ep.Subscribe, rpc, natsbridge.SubjectDiscover)
	if ep.Response == nil || ep.Response.MaxMsgs < 1 {
		t.Errorf("ea allow_responses %+v, want at least one response per request", ep.Response)
	}
	perm("go", "publish", gp.Publish, rpc, natsbridge.SubjectDiscover)
	perm("go", "subscribe", gp.Subscribe, natsbridge.SubjectHello, natsbridge.SubjectBye, evt, "_INBOX.>")

	// nats-server refuses to start without the passwords (the conf comment).
	for _, v := range []string{"NATS_EA_PASS", "NATS_GO_PASS"} {
		t.Run("unset "+v, func(t *testing.T) {
			t.Setenv(v, "x") // restored after the subtest
			os.Unsetenv(v)
			if _, err := server.ProcessConfigFile(natsConf); err == nil || !strings.Contains(err.Error(), v) {
				t.Fatalf("err = %v, want an error naming %s", err, v)
			}
		})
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
