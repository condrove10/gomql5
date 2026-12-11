package mt5test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

// WireEA speaks the bytes GoBridge.mq5 sends with InpTransport=nats, without
// nats.go: a hand-written RFC 6455 client that mirrors
// mql5/Include/GoBridge/Ws.mqh, carrying the NATS text protocol as
// mql5/Include/GoBridge/Nats.mqh writes and parses it. It checks that a real
// nats-server (and the Go side behind it) accepts the EA's wire format, which
// NATSFakeEA, built on nats.go, cannot.
//
// What is mirrored, and from where:
//   - Ws.mqh Connect: the opening handshake (exact header set and order, a
//     16-byte random key), the Sec-WebSocket-Accept check, refusing
//     extensions. SendFrame: every frame masked, FIN set, opcode binary,
//     7/16/64-bit lengths. Decode: reserved bits, frame limit (64 MiB),
//     control frames (ping answered with pong, close echoed with its status
//     code), continuation frames, masked server frames accepted.
//   - Nats.mqh Open/Pump: WebSocket first, plain TCP when the TCP connect or
//     the handshake fails. Parse: INFO (max_payload), CONNECT+PING on INFO,
//     PONG makes it ready, PING answered, +OK, -ERR, MSG with 4 or 5 fields
//     and a UTF-8 byte count, 4096-byte line limit. SendConnect: the exact
//     CONNECT object. Subscribe/Publish: SUB and PUB lines, sids from 1.
//     Flush: PING and wait for its PONG.
//   - GoBridge.mq5 NatsOnReady/PublishHello/NatsRpc/NatsEvent/ByeJson/
//     NatsDiscover: SUB rpc (sid 1), SUB discover (sid 2), hello (after
//     OnDiscover on a discover), replies (an E_FAIL reply when
//     the response exceeds max_payload), events, bye. Respond, ErrorJson and
//     PollTicks: the reply and event objects, with the EA's keys in the EA's
//     order (WireResult, WireError, WireEvent). The result and data values
//     themselves come from the handlers and SendEvent, encoded by Go.
//
// Not mirrored: the EA's periodic client PING (every 20 s) and the periodic
// hello; call PublishHello for a heartbeat.
type WireEA struct {
	// Hello is published as the EA's hello. NewWire fills it like New does,
	// with Node, a 32-hex-digit Session and HeartbeatMs WireHeartbeatMs;
	// Transport is set on Connect.
	Hello    protocol.Hello
	Handlers map[string]Handler
	// User and Pass go into CONNECT (InpNatsUser, InpNatsPass).
	User, Pass string
	// Name and Version go into CONNECT; NewWire sets "gomql5-ea-<node>" and
	// Hello.EAVersion.
	Name, Version string
	// FragmentSize > 0 splits every outgoing WebSocket data message into
	// frames of at most that many payload bytes: a binary frame without FIN,
	// then continuation frames. The EA never does this; servers must accept it.
	FragmentSize int
	// ConnectTimeout bounds each TCP connect (Open's connect_ms, default 3 s).
	ConnectTimeout time.Duration
	// OnDiscover runs on gomql5.discover, on the read loop, before the hello
	// that answers it: GoBridge.mq5 NatsDiscover clears its tick
	// subscriptions there (docs/protocol.md). A test whose Handlers keep
	// subscription state resets it here.
	OnDiscover func()

	ea         *FakeEA
	conn       net.Conn
	ws         bool
	transport  string
	fallback   string
	maxPayload int64
	info       string
	wmu        sync.Mutex
	ready      chan struct{}
	done       chan struct{}
	// connectSent is only used by the read loop.
	connectSent bool

	mu         sync.Mutex
	changed    chan struct{}
	err        error
	errs       []string
	pings      int // server PINGs answered
	wsPings    int // WebSocket pings answered
	contFrames int // continuation frames sent (FragmentSize)
	pongs      int64
	closeSent  bool
	closeCode  int // status code of the server's close frame, -1 if none
	isReady    bool
	nextSid    int          // next SUB sid (Nats.mqh numbers them from 1)
	rpcSids    map[int]bool // sids added by SubscribeRPC
}

// Constants of Ws.mqh and Nats.mqh.
const (
	wsGUID           = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxFrame       = 64 << 20 // WS_MAX_FRAME
	wsMaxHead        = 16384    // WS_MAX_HEAD
	wsHandshake      = 5 * time.Second
	natsMaxControl   = 4096 // NATS_MAX_CONTROL
	natsStepTimeout  = 5 * time.Second
	natsDefaultMaxPL = 1048576

	wsOpCont   = 0x0
	wsOpText   = 0x1
	wsOpBinary = 0x2
	wsOpClose  = 0x8
	wsOpPing   = 0x9
	wsOpPong   = 0xA

	sidRPC      = 1
	sidDiscover = 2
)

// The EA's wire literals that WireEA sends, spelled out here (not taken from
// mt5/natsbridge) so the mirror stays independent of the Go side.
// natsbridge's TestEAWireMatchesContract parses them out of GoBridge.mq5 and
// Nats.mqh and compares the three: EA source, these, natsbridge.
const (
	WireSubjectHello    = "gomql5.hello"    // GoBridge.mq5 SUBJ_HELLO: prefix of WireHelloSubject
	WireSubjectBye      = "gomql5.bye"      // GoBridge.mq5 SUBJ_BYE: prefix of WireByeSubject
	WireSubjectDiscover = "gomql5.discover" // GoBridge.mq5 SUBJ_DISCOVER
	WireTransportTCP    = "nats-tcp"        // Nats.mqh CTcpStream::Transport
	WireTransportWS     = "nats-ws"         // Nats.mqh CWsStream::Transport
	// WireTooLarge prefixes the E_FAIL message of NatsRpc's oversize reply.
	WireTooLarge = "response too large: "
)

// WireByeKeys are the keys of GoBridge.mq5 ByeJson, in order.
var WireByeKeys = []string{"node", "session"}

// WireHeartbeatMs is GoBridge.mq5's default InpHeartbeatMs, the
// heartbeat_ms NewWire puts in the hello.
const WireHeartbeatMs = 2000

// WireHelloSubject is the subject PublishHello publishes on: SUBJ_HELLO+"."+g_node.
func WireHelloSubject(node string) string { return WireSubjectHello + "." + node }

// WireByeSubject is the subject NatsShutdown and ByeOnFreshConnection
// publish the bye on: SUBJ_BYE+"."+g_node.
func WireByeSubject(node string) string { return WireSubjectBye + "." + node }

// WireNatsUser is GoBridge.mq5 NatsUser: the user the EA logs in as. An
// empty InpNatsUser with a password set means "ea-"+node (one NATS user per
// node, docs/protocol.md "Auth"); with no password either, no user is sent.
func WireNatsUser(user, pass, node string) string {
	if user != "" {
		return user
	}
	if pass != "" {
		return "ea-" + node
	}
	return ""
}

// WireRPCSubject is the subject NatsOnReady subscribes first (sid 1).
func WireRPCSubject(node string) string { return "gomql5." + node + ".rpc" }

// WireEventSubject is the subject NatsEvent publishes event on.
func WireEventSubject(node, event string) string { return "gomql5." + node + ".evt." + event }

// NewWire returns a wire-level fake EA for node that authenticates as
// user/pass, with the same default hello and handlers as New. An empty user
// with a password logs in as "ea-"+node, as the EA does (WireNatsUser).
func NewWire(node, user, pass string) *WireEA {
	base := New("")
	h := base.Hello
	h.Token = ""
	var s [16]byte
	_, _ = rand.Read(s[:])
	h.Node, h.Session = node, hex.EncodeToString(s[:])
	h.HeartbeatMs = WireHeartbeatMs
	return &WireEA{Hello: h, Handlers: base.Handlers, User: user, Pass: pass,
		Name: "gomql5-ea-" + node, Version: h.EAVersion}
}

// Connect opens the connection like CNatsClient.Open: ws://host:wsPort first
// (when wsPort > 0), nats://host:tcpPort when that connect or handshake fails.
// It returns once the NATS handshake is done, the rpc and discover subjects
// are subscribed and the hello is published (NatsOnReady).
func (w *WireEA) Connect(host string, wsPort, tcpPort int) error {
	if w.conn != nil {
		return errors.New("mt5test: already connected")
	}
	w.ea = &FakeEA{Handlers: w.Handlers}
	w.maxPayload = natsDefaultMaxPL
	w.ready, w.done, w.changed = make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.closeCode = -1
	w.nextSid, w.rpcSids = sidDiscover+1, map[int]bool{}
	cto := w.ConnectTimeout
	if cto <= 0 {
		cto = 3 * time.Second
	}
	var rest []byte
	if wsPort > 0 {
		c, r, err := wsDial(host, wsPort, cto)
		if err == nil {
			w.conn, w.ws, w.transport, rest = c, true, WireTransportWS, r
		} else {
			w.fallback = err.Error()
		}
	}
	if w.conn == nil {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(tcpPort)), cto)
		if err != nil {
			return fmt.Errorf("tcp: %w", err)
		}
		w.conn, w.transport = c, WireTransportTCP
	}
	w.Hello.Transport = w.transport
	go w.readLoop(rest)
	t := time.NewTimer(2 * natsStepTimeout) // INFO, then the PONG to CONNECT
	defer t.Stop()
	select {
	case <-w.ready:
	case <-w.done:
		return fmt.Errorf("mt5test: nats handshake: %w", w.Err())
	case <-t.C:
		w.conn.Close()
		<-w.done
		return errors.New("mt5test: nats handshake: no INFO/PONG in time")
	}
	if err := w.sendStr("SUB " + WireRPCSubject(w.Hello.Node) + " " + strconv.Itoa(sidRPC) + "\r\n"); err != nil {
		return err
	}
	if err := w.sendStr("SUB " + WireSubjectDiscover + " " + strconv.Itoa(sidDiscover) + "\r\n"); err != nil {
		return err
	}
	return w.PublishHello()
}

// wsDial connects and runs the opening handshake exactly as Ws.mqh does.
// rest holds bytes that followed the response head.
func wsDial(host string, port int, timeout time.Duration) (net.Conn, []byte, error) {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s:%d failed: %w", host, port, err)
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := "GET / HTTP/1.1\r\n" +
		"Host: " + host + ":" + strconv.Itoa(port) + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	fail := func(why string) (net.Conn, []byte, error) {
		c.Close()
		return nil, nil, errors.New("ws handshake: " + why)
	}
	if _, err := c.Write([]byte(req)); err != nil {
		return fail("send failed: " + err.Error())
	}
	_ = c.SetReadDeadline(time.Now().Add(wsHandshake))
	var buf []byte
	tmp := make([]byte, 4096)
	he := -1
	for he < 0 {
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		he = bytes.Index(buf, []byte("\r\n\r\n"))
		if he >= 0 {
			break
		}
		if len(buf) > wsMaxHead {
			return fail("response head too large")
		}
		if err != nil {
			return fail("read failed: " + err.Error())
		}
	}
	_ = c.SetReadDeadline(time.Time{})
	lines := strings.Split(string(buf[:he]), "\n")
	status := strings.Fields(strings.TrimRight(lines[0], "\r\n "))
	if len(status) < 2 || !strings.HasPrefix(status[0], "HTTP/") || status[1] != "101" {
		return fail(fmt.Sprintf("unexpected status '%s'", strings.TrimRight(lines[0], "\r")))
	}
	upgrade, connection, accept := false, false, ""
	for _, l := range lines[1:] {
		k, v, ok := strings.Cut(strings.TrimRight(l, "\r\n "), ":")
		if !ok || k == "" {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		lv := strings.ToLower(v)
		switch {
		case k == "upgrade" && lv == "websocket":
			upgrade = true
		case k == "connection" && strings.Contains(lv, "upgrade"):
			connection = true
		case k == "sec-websocket-accept":
			accept = v
		case k == "sec-websocket-extensions" && v != "":
			return fail("server chose extensions '" + v + "' that were not offered")
		}
	}
	if !upgrade || !connection {
		return fail("missing Upgrade/Connection headers")
	}
	if want := WSAccept(key); accept != want {
		return fail(fmt.Sprintf("Sec-WebSocket-Accept mismatch (got '%s', want '%s')", accept, want))
	}
	return c, buf[he+4:], nil
}

// WSAccept returns base64(SHA1(key + GUID)), RFC 6455 section 4.2.2.
func WSAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// Transport is WireTransportWS or WireTransportTCP once connected.
func (w *WireEA) Transport() string { return w.transport }

// Fallback is why the WebSocket was not used ("" when it was, or not tried).
func (w *WireEA) Fallback() string { return w.fallback }

// MaxPayload is the server's max_payload from INFO.
func (w *WireEA) MaxPayload() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.maxPayload
}

// Info returns the server's INFO line.
func (w *WireEA) Info() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.info
}

// Requests returns every request received so far (as decoded flat objects).
func (w *WireEA) Requests() []map[string]any {
	if w.ea == nil {
		return nil
	}
	return w.ea.Requests()
}

// ServerErrors returns the -ERR texts received after the connection was ready.
func (w *WireEA) ServerErrors() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.errs...)
}

// Done is closed when the connection ended; Err says why.
func (w *WireEA) Done() <-chan struct{} { return w.done }

// Err is why the connection ended (nil while it is up).
func (w *WireEA) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// CloseCode is the status code of the server's WebSocket close frame, -1 if
// none was received.
func (w *WireEA) CloseCode() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closeCode
}

// ContinuationFrames is the number of continuation frames sent so far
// (non-zero only with FragmentSize set and a message longer than it).
func (w *WireEA) ContinuationFrames() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.contFrames
}

// WaitServerPings waits until at least n server PINGs have been answered with
// PONG, the connection ends, or timeout passes.
func (w *WireEA) WaitServerPings(n int, timeout time.Duration) error {
	return w.waitFor(timeout, func() bool { return w.pings >= n }, func() string {
		return fmt.Sprintf("%d server PINGs answered, want %d", w.pings, n)
	})
}

// WaitWSPings is WaitServerPings for WebSocket ping control frames.
func (w *WireEA) WaitWSPings(n int, timeout time.Duration) error {
	return w.waitFor(timeout, func() bool { return w.wsPings >= n }, func() string {
		return fmt.Sprintf("%d websocket pings answered, want %d", w.wsPings, n)
	})
}

func (w *WireEA) waitFor(timeout time.Duration, ok func() bool, what func() string) error {
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		w.mu.Lock()
		if ok() {
			w.mu.Unlock()
			return nil
		}
		if w.err != nil {
			err := fmt.Errorf("mt5test: %s; connection ended: %w", what(), w.err)
			w.mu.Unlock()
			return err
		}
		ch := w.changed
		w.mu.Unlock()
		select {
		case <-ch:
		case <-t.C:
			w.mu.Lock()
			defer w.mu.Unlock()
			return fmt.Errorf("mt5test: %s after %v", what(), timeout)
		}
	}
}

// notify wakes waitFor; call with w.mu held.
func (w *WireEA) notify() {
	close(w.changed)
	w.changed = make(chan struct{})
}

// PublishHello publishes the hello on gomql5.hello.<node> (PublishHello in
// the EA).
func (w *WireEA) PublishHello() error {
	h := w.Hello
	// The keys and order of the EA's CJsonWriter calls.
	b := `{"type":` + mqlQuote(h.Type) +
		`,"proto":` + strconv.Itoa(h.Proto) +
		`,"ea_version":` + mqlQuote(h.EAVersion) +
		`,"build":` + strconv.FormatInt(int64(h.Build), 10) +
		`,"login":` + strconv.FormatInt(int64(h.Login), 10) +
		`,"server":` + mqlQuote(h.Server) +
		`,"company":` + mqlQuote(h.Company) +
		`,"node":` + mqlQuote(h.Node) +
		`,"session":` + mqlQuote(h.Session) +
		`,"transport":` + mqlQuote(h.Transport) +
		`,"heartbeat_ms":` + strconv.Itoa(h.HeartbeatMs) + "}"
	return w.Publish(WireHelloSubject(h.Node), "", []byte(b))
}

// SendEvent publishes an event object on gomql5.<node>.evt.<event> (NatsEvent).
func (w *WireEA) SendEvent(event string, data any) error {
	d, err := mqlValue(data)
	if err != nil {
		return err
	}
	return w.Publish(WireEventSubject(w.Hello.Node, event), "", WireEvent(event, d))
}

// WireResult is GoBridge.mq5 Respond's success object: its string literal
// prefix with the id, then the result ("null" when empty), then "}".
func WireResult(id int64, result []byte) []byte {
	if len(result) == 0 {
		result = []byte("null")
	}
	b := []byte(`{"type":"res","id":` + strconv.FormatInt(id, 10) + `,"ok":true,"result":`)
	return append(append(b, result...), '}')
}

// WireError is GoBridge.mq5 ErrorJson: type, id, ok, error{code, message}.
func WireError(id int64, code int, message string) []byte {
	return []byte(`{"type":"res","id":` + strconv.FormatInt(id, 10) + `,"ok":false,"error":{"code":` +
		strconv.Itoa(code) + `,"message":` + mqlQuote(message) + "}}")
}

// WireEvent is the event object of GoBridge.mq5 PollTicks: type, event,
// data.
func WireEvent(event string, data []byte) []byte {
	b := []byte(`{"type":"event","event":` + mqlQuote(event) + `,"data":`)
	return append(append(b, data...), '}')
}

// mqlValue encodes a handler result or event payload as JSON without Go's
// HTML escaping, which CJsonWriter does not do.
func mqlValue(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// Bye publishes {"node","session"} on gomql5.bye.<node> and waits for the server to
// have it (NatsShutdown: Publish, then Flush(1000)). It does not disconnect.
func (w *WireEA) Bye() error {
	vals := map[string]string{"node": w.Hello.Node, "session": w.Hello.Session}
	b := "{"
	for i, k := range WireByeKeys {
		if i > 0 {
			b += ","
		}
		b += mqlQuote(k) + ":" + mqlQuote(vals[k])
	}
	b += "}"
	if err := w.Publish(WireByeSubject(w.Hello.Node), "", []byte(b)); err != nil {
		return err
	}
	return w.Flush(time.Second)
}

// Publish sends PUB <subject> [reply] <bytes> with the payload, as one write
// (one WebSocket message). The byte count is len(payload): UTF-8 bytes. A
// payload over the server's max_payload is refused, as the EA does.
func (w *WireEA) Publish(subject, reply string, payload []byte) error {
	if mp := w.MaxPayload(); int64(len(payload)) > mp {
		return fmt.Errorf("payload of %d bytes exceeds the server's max_payload %d", len(payload), mp)
	}
	head := "PUB " + subject
	if reply != "" {
		head += " " + reply
	}
	head += " " + strconv.Itoa(len(payload)) + "\r\n"
	msg := make([]byte, 0, len(head)+len(payload)+2)
	msg = append(append(append(msg, head...), payload...), '\r', '\n')
	return w.send(msg)
}

// SubscribeRPC sends SUB <subject> <sid> with the next sid (Nats.mqh numbers
// subscriptions from 1; rpc and discover hold 1 and 2) and answers every
// message on it with Handlers, like a request on the EA's own rpc subject.
// The EA itself subscribes only gomql5.<its node>.rpc: this is what a
// terminal set up, or compromised, to take another node's requests would
// send. Whether the server allowed it shows after Flush, as a ServerErrors
// entry ("Permissions Violation for Subscription to ...") when it did not.
func (w *WireEA) SubscribeRPC(subject string) error {
	w.mu.Lock()
	sid := w.nextSid
	w.nextSid++
	w.rpcSids[sid] = true
	w.mu.Unlock()
	return w.sendStr("SUB " + subject + " " + strconv.Itoa(sid) + "\r\n")
}

// Flush sends PING and waits up to timeout for its PONG.
func (w *WireEA) Flush(timeout time.Duration) error {
	w.mu.Lock()
	want := w.pongs + 1
	w.mu.Unlock()
	if err := w.sendStr("PING\r\n"); err != nil {
		return err
	}
	return w.waitFor(timeout, func() bool { return w.pongs >= want }, func() string { return "no PONG to flush" })
}

// Close ends the connection. On a WebSocket it runs the close handshake
// first: a close frame with status 1000, then up to wait for the server's.
func (w *WireEA) Close() error {
	if w.conn == nil {
		return errors.New("mt5test: not connected")
	}
	if w.ws {
		w.mu.Lock()
		sent := w.closeSent || w.err != nil
		w.mu.Unlock()
		if !sent && w.sendFrame(wsOpClose, []byte{1000 >> 8, 1000 & 0xFF}) == nil {
			t := time.NewTimer(time.Second)
			select {
			case <-w.done:
			case <-t.C:
			}
			t.Stop()
		}
	}
	w.conn.Close()
	<-w.done
	return nil
}

func (w *WireEA) sendStr(s string) error { return w.send([]byte(s)) }

// send writes application bytes: raw on TCP, one masked binary message on a
// WebSocket (split into continuation frames when FragmentSize > 0).
func (w *WireEA) send(b []byte) error {
	if !w.ws {
		w.wmu.Lock()
		defer w.wmu.Unlock()
		_, err := w.conn.Write(b)
		return err
	}
	if w.FragmentSize <= 0 || len(b) <= w.FragmentSize {
		return w.sendFrame(wsOpBinary, b)
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	op := byte(wsOpBinary)
	for len(b) > 0 {
		n := min(w.FragmentSize, len(b))
		if err := w.writeFrameLocked(op, b[:n], n == len(b)); err != nil {
			return err
		}
		if op == wsOpCont {
			w.mu.Lock()
			w.contFrames++
			w.mu.Unlock()
		}
		b, op = b[n:], wsOpCont
	}
	return nil
}

// sendFrame writes one complete (FIN) frame.
func (w *WireEA) sendFrame(op byte, data []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return w.writeFrameLocked(op, data, true)
}

// writeFrameLocked builds a frame like Ws.mqh SendFrame: always masked, with
// the 7-, 16- or 64-bit length form.
func (w *WireEA) writeFrameLocked(op byte, data []byte, fin bool) error {
	n := len(data)
	f := make([]byte, 0, 14+n)
	b0 := op & 0x0F
	if fin {
		b0 |= 0x80
	}
	f = append(f, b0)
	switch {
	case n > 65535:
		f = append(f, 0x80|127)
		for k := 7; k >= 0; k-- {
			f = append(f, byte(uint64(n)>>(8*k)))
		}
	case n > 125:
		f = append(f, 0x80|126, byte(n>>8), byte(n))
	default:
		f = append(f, 0x80|byte(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	f = append(f, mask[:]...)
	for i, c := range data {
		f = append(f, c^mask[i&3])
	}
	if _, err := w.conn.Write(f); err != nil {
		return err
	}
	if op == wsOpClose {
		w.mu.Lock()
		w.closeSent = true
		w.mu.Unlock()
	}
	return nil
}

// readLoop reads the socket, decodes WebSocket frames (if any) into the NATS
// byte stream and parses it, until the connection fails or closes.
func (w *WireEA) readLoop(rest []byte) {
	err := w.read(rest)
	w.mu.Lock()
	w.err = err
	w.notify()
	w.mu.Unlock()
	w.conn.Close()
	close(w.done)
}

func (w *WireEA) read(rx []byte) error {
	var in []byte  // NATS byte stream
	var inMsg bool // inside a fragmented WebSocket message
	tmp := make([]byte, 64<<10)
	for {
		if len(rx) > 0 {
			if !w.ws {
				in, rx = append(in, rx...), rx[:0]
			} else {
				var err error
				if rx, in, inMsg, err = w.decode(rx, in, inMsg); err != nil {
					return err
				}
			}
			var err error
			if in, err = w.parse(in); err != nil {
				return err
			}
		}
		n, err := w.conn.Read(tmp)
		if n > 0 {
			rx = append(rx, tmp[:n]...)
			continue
		}
		if err != nil {
			if w.ws {
				return errors.New("ws: read failed: " + err.Error())
			}
			return errors.New("read failed: " + err.Error())
		}
	}
}

// decode handles every complete frame in rx (Ws.mqh Decode) and returns the
// unconsumed bytes and the grown NATS stream.
func (w *WireEA) decode(rx, in []byte, inMsg bool) ([]byte, []byte, bool, error) {
	for len(rx) >= 2 {
		b0, b1 := rx[0], rx[1]
		fin, op := b0&0x80 != 0, b0&0x0F
		if b0&0x70 != 0 {
			return nil, nil, false, errors.New("ws: reserved bits set (no extension was negotiated)")
		}
		masked := b1&0x80 != 0
		l := uint64(b1 & 0x7F)
		hdr := 2
		switch l {
		case 126:
			if len(rx) < 4 {
				return rx, in, inMsg, nil
			}
			l, hdr = uint64(rx[2])<<8|uint64(rx[3]), 4
		case 127:
			if len(rx) < 10 {
				return rx, in, inMsg, nil
			}
			l = 0
			for k := range 8 {
				l = l<<8 | uint64(rx[2+k])
			}
			hdr = 10
		}
		if l > wsMaxFrame {
			return nil, nil, false, fmt.Errorf("ws: frame of %d bytes exceeds %d", l, wsMaxFrame)
		}
		mk := hdr
		if masked {
			hdr += 4
		}
		plen := int(l)
		if len(rx) < hdr+plen {
			return rx, in, inMsg, nil
		}
		p := rx[hdr : hdr+plen]
		if masked { // servers must not mask; Ws.mqh accepts it anyway
			for i := range p {
				p[i] ^= rx[mk+(i&3)]
			}
		}
		if op >= 0x8 {
			if !fin || plen > 125 {
				return nil, nil, false, errors.New("ws: bad control frame")
			}
			switch op {
			case wsOpClose:
				code := -1
				if plen >= 2 {
					code = int(p[0])<<8 | int(p[1])
				}
				w.mu.Lock()
				sent := w.closeSent
				w.closeCode = code
				w.mu.Unlock()
				if !sent {
					var body []byte
					if plen >= 2 {
						body = append(body, p[:2]...) // echo the status code
					}
					_ = w.sendFrame(wsOpClose, body)
				}
				why := "ws: server closed the connection"
				if plen >= 2 {
					why = fmt.Sprintf("ws: server closed the connection (%d%s)", code, strings.TrimRight(" "+string(p[2:]), " "))
				}
				return nil, nil, false, errors.New(why)
			case wsOpPing:
				if err := w.sendFrame(wsOpPong, append([]byte(nil), p...)); err != nil {
					return nil, nil, false, err
				}
				w.mu.Lock()
				w.wsPings++
				w.notify()
				w.mu.Unlock()
			case wsOpPong:
			default:
				return nil, nil, false, fmt.Errorf("ws: unknown control opcode %d", op)
			}
		} else {
			switch op {
			case wsOpCont:
				if !inMsg {
					return nil, nil, false, errors.New("ws: continuation frame without a message")
				}
			case wsOpText, wsOpBinary:
				if inMsg {
					return nil, nil, false, errors.New("ws: new message inside a fragmented one")
				}
			default:
				return nil, nil, false, fmt.Errorf("ws: unknown opcode %d", op)
			}
			inMsg = !fin
			in = append(in, p...)
		}
		rx = rx[hdr+plen:]
	}
	return rx, in, inMsg, nil
}

// parse handles every complete protocol line and message in in (Nats.mqh
// Parse) and returns what is left.
func (w *WireEA) parse(in []byte) ([]byte, error) {
	for len(in) > 0 {
		eol := bytes.Index(in, []byte("\r\n"))
		if eol < 0 {
			if len(in) > natsMaxControl {
				return nil, errors.New("protocol line too long")
			}
			return in, nil
		}
		if eol > natsMaxControl {
			return nil, errors.New("protocol line too long")
		}
		line := string(in[:eol])
		op := strings.ToUpper(line[:min(4, len(line))])
		if op == "MSG " || op == "MSG\t" {
			f := strings.Fields(line)
			if len(f) != 4 && len(f) != 5 {
				return nil, errors.New("bad MSG line: " + line)
			}
			nbytes, err := strconv.ParseInt(f[len(f)-1], 10, 64)
			if err != nil || nbytes < 0 || nbytes > w.MaxPayload() {
				return nil, errors.New("bad MSG size: " + line)
			}
			need := eol + 2 + int(nbytes) + 2
			if len(in) < need {
				return in, nil // wait for the rest of the payload
			}
			if in[need-2] != '\r' || in[need-1] != '\n' {
				return nil, errors.New("MSG payload not followed by CRLF")
			}
			data := append([]byte(nil), in[eol+2:eol+2+int(nbytes)]...)
			sid, _ := strconv.Atoi(f[2])
			reply := ""
			if len(f) == 5 {
				reply = f[3]
			}
			if err := w.onMsg(sid, reply, data); err != nil {
				return nil, err
			}
			in = in[need:]
			continue
		}
		in = in[eol+2:]
		up := strings.ToUpper(line)
		switch {
		case up == "PING":
			if err := w.sendStr("PONG\r\n"); err != nil {
				return nil, err
			}
			w.mu.Lock()
			w.pings++
			w.notify()
			w.mu.Unlock()
		case up == "PONG":
			w.mu.Lock()
			w.pongs++
			first := !w.isReady
			w.isReady = true
			w.notify()
			w.mu.Unlock()
			if first {
				close(w.ready)
			}
		case up == "+OK":
		case strings.HasPrefix(up, "-ERR"):
			e := strings.TrimSpace(line[4:])
			w.mu.Lock()
			ready := w.isReady
			if ready {
				w.errs = append(w.errs, e)
				w.notify()
			}
			w.mu.Unlock()
			if !ready {
				return nil, errors.New("server: " + e)
			}
		case strings.HasPrefix(up, "INFO ") || strings.HasPrefix(up, "INFO\t"):
			w.mu.Lock()
			w.info = line
			w.maxPayload = jsonNumber(line, "max_payload", natsDefaultMaxPL)
			w.mu.Unlock()
			if !w.connectSent { // NATS_WAIT_INFO
				w.connectSent = true
				if err := w.sendStr(w.connectLine()); err != nil {
					return nil, err
				}
			}
		default:
			return nil, errors.New("unexpected protocol line: " + line[:min(80, len(line))])
		}
	}
	return in, nil
}

// connectLine is SendConnect's CONNECT object followed by PING, byte for byte.
func (w *WireEA) connectLine() string {
	c := `CONNECT {"verbose":false,"pedantic":false`
	if u := WireNatsUser(w.User, w.Pass, w.Hello.Node); u != "" {
		c += `,"user":"` + natsJSONEsc(u) + `","pass":"` + natsJSONEsc(w.Pass) + `"`
	}
	c += `,"name":"` + natsJSONEsc(w.Name) + `","lang":"mql5","version":"` + natsJSONEsc(w.Version) + `"`
	c += `,"protocol":1,"echo":false,"headers":false,"no_responders":false}` + "\r\nPING\r\n"
	return c
}

// onMsg dispatches a received message like NatsTimer: rpc requests are
// answered on the reply subject (also on SubscribeRPC's sids), discover runs
// OnDiscover (NatsDiscover's clear) and is then answered with the hello.
func (w *WireEA) onMsg(sid int, reply string, data []byte) error {
	w.mu.Lock()
	rpc := sid == sidRPC || w.rpcSids[sid]
	w.mu.Unlock()
	switch {
	case rpc:
		id, res, perr, err := w.ea.dispatch(data)
		if err != nil || perr == NoReply || reply == "" {
			return nil
		}
		var out []byte
		if perr != nil {
			out = WireError(id, perr.Code, perr.Message)
		} else if out, err = mqlValue(res); err != nil {
			return nil
		} else {
			out = WireResult(id, out)
		}
		if int64(len(out)) > w.MaxPayload() {
			// NatsRpc: too large for max_payload, answer with an error instead.
			why := fmt.Sprintf("payload of %d bytes exceeds the server's max_payload %d", len(out), w.MaxPayload())
			out = WireError(id, protocol.ErrCodeFail, WireTooLarge+why)
		}
		return w.Publish(reply, "", out)
	case sid == sidDiscover:
		if w.OnDiscover != nil {
			w.OnDiscover()
		}
		return w.PublishHello()
	}
	return nil
}

// natsJSONEsc mirrors CNatsClient::JsonEsc: '"' and '\' escaped, other
// control characters as \u00XX, everything else as is.
func natsJSONEsc(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c < 32:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// mqlQuote mirrors CJsonWriter::Quote: \" \\ \n \r \t, other control
// characters as \u00XX, non-ASCII as raw UTF-8.
func mqlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 32:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// jsonNumber mirrors CNatsClient::JsonNumber: the digits after "key", or def.
func jsonNumber(s, key string, def int64) int64 {
	k := strings.Index(s, `"`+key+`"`)
	if k < 0 {
		return def
	}
	i := k + len(key) + 2
	for i < len(s) && (s[i] == ' ' || s[i] == ':') {
		i++
	}
	st := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == st {
		return def
	}
	v, err := strconv.ParseInt(s[st:i], 10, 64)
	if err != nil {
		return def
	}
	return v
}
