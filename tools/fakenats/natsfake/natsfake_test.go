package natsfake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
)

var clientStream = []byte("CONNECT {\"verbose\":false,\"pass\":\"x\"}\r\nPING\r\n" +
	"SUB gomql5.t3.rpc 1\r\nsub gomql5.discover q 2\r\n" +
	"PUB gomql5.hello 11\r\n{\"a\":\"b\r\n\"}\r\n" + // CRLF inside the payload
	"PUB _INBOX.x.1 r.2 0\r\n\r\n" +
	"UNSUB 1\r\nPONG\r\n")

func kinds(evs []Event) []string {
	var k []string
	for _, e := range evs {
		k = append(k, e.Kind+" "+e.Subject+" "+e.Reply+" "+e.Sid+" "+string(e.Data))
	}
	return k
}

func feedAll(t *testing.T, chunks ...[]byte) []Event {
	t.Helper()
	var p Parser
	var all []Event
	for _, c := range chunks {
		evs, err := p.Feed(c, time.Time{})
		if err != nil {
			t.Fatalf("Feed: %v", err)
		}
		all = append(all, evs...)
	}
	return all
}

// The parser is the server's view of what the EA sent, so it must not depend
// on how TCP or WebSocket split the bytes.
func TestParserEverySplit(t *testing.T) {
	want := kinds(feedAll(t, clientStream))
	if len(want) != 8 {
		t.Fatalf("one-shot parse gave %d events: %q", len(want), want)
	}
	if want[4] != "PUB gomql5.hello   {\"a\":\"b\r\n\"}" || want[5] != "PUB _INBOX.x.1 r.2  " {
		t.Fatalf("PUB events: %q", want[4:6])
	}
	for i := 0; i <= len(clientStream); i++ {
		got := kinds(feedAll(t, clientStream[:i], clientStream[i:]))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("split at %d: got %q, want %q", i, got, want)
		}
	}
	var bytewise [][]byte
	for i := range clientStream {
		bytewise = append(bytewise, clientStream[i:i+1])
	}
	if got := kinds(feedAll(t, bytewise...)); !reflect.DeepEqual(got, want) {
		t.Fatalf("byte by byte: got %q", got)
	}
}

func TestParserRejects(t *testing.T) {
	for name, in := range map[string]string{
		"unknown op":              "HELLO\r\n",
		"payload no CRLF":         "PUB a 2\r\nabXY",
		"bad size":                "PUB a -1\r\n",
		"long control line":       strings.Repeat("x", MaxControlLine+1),
		"SUB fields":              "SUB a\r\n",
		"long SUB line with CRLF": "SUB " + strings.Repeat("a", MaxControlLine) + " 1\r\n",
	} {
		var p Parser
		if _, err := p.Feed([]byte(in), time.Time{}); err == nil {
			t.Errorf("%s: no error for %q", name, in)
		}
	}
	p := Parser{MaxPayload: 3}
	evs, err := p.Feed([]byte("PUB a 4\r\nabcd\r\nPUB a 3\r\nabc\r\n"), time.Time{})
	if err != nil || len(evs) != 2 || evs[0].Err == "" || evs[1].Err != "" {
		t.Fatalf("max_payload flagging: %v %+v", err, evs)
	}
}

func TestMsg(t *testing.T) {
	if got := string(Msg("s", "1", "r", []byte("ab"))); got != "MSG s 1 r 2\r\nab\r\n" {
		t.Fatalf("Msg with reply: %q", got)
	}
	if got := string(Msg("s", "1", "", nil)); got != "MSG s 1 0\r\n\r\n" {
		t.Fatalf("Msg without reply: %q", got)
	}
}

// clientFrame is a masked client-to-server frame.
func clientFrame(fin bool, op byte, payload []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	var h []byte
	n := len(payload)
	switch {
	case n <= 125:
		h = []byte{b0, 0x80 | byte(n)}
	case n <= 0xFFFF:
		h = []byte{b0, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		h = make([]byte, 10)
		h[0], h[1] = b0, 0x80|127
		binary.BigEndian.PutUint64(h[2:], uint64(n))
	}
	mask := []byte{0x12, 0x34, 0x56, 0x78}
	h = append(h, mask...)
	for i, c := range payload {
		h = append(h, c^mask[i&3])
	}
	return h
}

func TestFrames(t *testing.T) {
	for _, n := range []int{0, 1, 125, 126, 65535, 65536} {
		p := bytes.Repeat([]byte{'z'}, n)
		f, err := ReadFrame(bytes.NewReader(clientFrame(true, OpBinary, p)), 1<<20)
		if err != nil || !f.Fin || f.Op != OpBinary || !f.Masked || !bytes.Equal(f.Payload, p) {
			t.Fatalf("masked frame of %d bytes: %v fin=%v op=%d masked=%v len=%d", n, err, f.Fin, f.Op, f.Masked, len(f.Payload))
		}
		f, err = ReadFrame(bytes.NewReader(Frame(false, OpCont, p)), 1<<20)
		if err != nil || f.Fin || f.Op != OpCont || f.Masked || !bytes.Equal(f.Payload, p) {
			t.Fatalf("server frame of %d bytes: %v", n, err)
		}
	}
	if _, err := ReadFrame(bytes.NewReader(Frame(true, OpBinary, make([]byte, 200))), 100); err == nil {
		t.Fatal("no error for a frame above max")
	}
}

func TestAcceptKey(t *testing.T) {
	// RFC 6455 section 1.3.
	if got := AcceptKey("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("AcceptKey = %q", got)
	}
}

const goodUpgrade = "GET / HTTP/1.1\r\nHost: h:8080\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
	"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"

func TestReadUpgrade(t *testing.T) {
	u, err := ReadUpgrade(bufio.NewReader(strings.NewReader(goodUpgrade)))
	if err != nil || u.Key != "dGhlIHNhbXBsZSBub25jZQ==" {
		t.Fatalf("good request: %v %+v", err, u)
	}
	for _, bad := range []struct{ from, to string }{
		{"Version: 13", "Version: 8"},
		{"Upgrade: websocket", "Upgrade: h2c"},
		{"Host: h:8080\r\n", ""},
		{"GET", "POST"},
		{"Version: 13\r\n", "Version: 13\r\nSec-WebSocket-Extensions: permessage-deflate\r\n"},
	} {
		req := strings.Replace(goodUpgrade, bad.from, bad.to, 1)
		if _, err := ReadUpgrade(bufio.NewReader(strings.NewReader(req))); err == nil {
			t.Errorf("no error with %q -> %q", bad.from, bad.to)
		}
	}
}

// A client that splits the NATS stream across fragments and interleaves a
// ping must produce the same events as a whole write; refusals are recorded.
func TestServerWebSocket(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dial := func() (net.Conn, *bufio.Reader) {
		nc, err := net.Dial("tcp", s.WSAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := nc.Write([]byte(goodUpgrade)); err != nil {
			t.Fatal(err)
		}
		return nc, bufio.NewReader(nc)
	}

	nc, br := dial()
	defer nc.Close()
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, " 101 ") {
		t.Fatalf("status %q %v", status, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			break
		}
	}
	c, err := s.Next(ctx)
	if err != nil || c.Transport != TransportWS {
		t.Fatalf("Next: %v %+v", err, c)
	}
	var w []byte
	w = append(w, clientFrame(false, OpBinary, clientStream[:7])...)
	w = append(w, clientFrame(true, OpPing, []byte("p"))...)
	w = append(w, clientFrame(true, OpCont, clientStream[7:])...)
	if _, err := nc.Write(w); err != nil {
		t.Fatal(err)
	}
	want := append(kinds([]Event{{Kind: KindWSPing, Data: []byte("p")}}), kinds(feedAll(t, clientStream))...)
	var got []Event
	for len(got) < len(want) {
		select {
		case e := <-c.Events():
			got = append(got, e)
		case <-ctx.Done():
			t.Fatalf("got %q", kinds(got))
		}
	}
	if k := kinds(got); !reflect.DeepEqual(k, want) {
		t.Fatalf("events %q, want %q", k, want)
	}
	if err := c.Send([]byte("PONG\r\n")); err != nil {
		t.Fatal(err)
	}
	f, err := ReadFrame(br, 1<<10)
	if err != nil || f.Op != OpBinary || string(f.Payload) != "PONG\r\n" {
		t.Fatalf("server frame: %v %+v", err, f)
	}

	s.SetWSMode(WSRefuse400)
	nc2, br2 := dial()
	defer nc2.Close()
	resp, err := io.ReadAll(br2)
	if err != nil || !bytes.HasPrefix(resp, []byte("HTTP/1.1 400 ")) {
		t.Fatalf("refusal: %q %v", resp, err)
	}
	select {
	case r := <-s.Refusals():
		if r.Err != "" {
			t.Fatalf("valid request recorded as invalid: %s", r.Err)
		}
	case <-ctx.Done():
		t.Fatal("no refusal recorded")
	}
}

func goodHello() Hello {
	ms := 2000
	return Hello{Type: "hello", Proto: 1, EAVersion: "0.1.0", Node: "t3",
		Session: "0123456789abcdef0123456789abcdef", Transport: TransportWS, HeartbeatMs: &ms}
}

// CheckHello is the oracle behind every accepted session: each contract
// clause must be able to fail.
func TestCheckHello(t *testing.T) {
	for _, beat := range []time.Duration{0, 2 * time.Second} {
		if err := CheckHello(goodHello(), "t3", TransportWS, beat); err != nil {
			t.Fatalf("good hello, beat %s: %v", beat, err)
		}
	}
	tok := "secret"
	setMs := func(v int) func(*Hello) { return func(h *Hello) { h.HeartbeatMs = &v } }
	for name, c := range map[string]struct {
		mut  func(*Hello)
		want string
		beat time.Duration
	}{
		"no heartbeat_ms":                 {func(h *Hello) { h.HeartbeatMs = nil }, "no heartbeat_ms", 0},
		"heartbeat_ms 99":                 {setMs(99), "heartbeat_ms 99 is below 100", 0},
		"heartbeat_ms 0":                  {setMs(0), "heartbeat_ms 0 is below 100", 0},
		"heartbeat_ms not InpHeartbeatMs": {setMs(2000), "heartbeat_ms 2000 (want 500, InpHeartbeatMs)", 500 * time.Millisecond},
		"token":                           {func(h *Hello) { h.Token = &tok }, "carries a token", 0},
		"empty token":                     {func(h *Hello) { e := ""; h.Token = &e }, "carries a token", 0},
		"31 hex session":                  {func(h *Hello) { h.Session = h.Session[:31] }, "not 32 hex", 0},
		"upper-case session":              {func(h *Hello) { h.Session = strings.ToUpper(h.Session) }, "not 32 hex", 0},
		"wrong node":                      {func(h *Hello) { h.Node = "t4" }, `node "t4"`, 0},
		"wrong transport":                 {func(h *Hello) { h.Transport = TransportTCP }, `transport "nats-tcp"`, 0},
		"proto 2":                         {func(h *Hello) { h.Proto = 2 }, "proto 2", 0},
		"type res":                        {func(h *Hello) { h.Type = "res" }, `type "res"`, 0},
	} {
		h := goodHello()
		c.mut(&h)
		err := CheckHello(h, "t3", TransportWS, c.beat)
		if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ErrContract) {
			t.Errorf("%s: got %v, want a contract error containing %q", name, err, c.want)
		}
	}
}

func TestCheckConnect(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"verbose": false, "pedantic": false, "lang": "mql5", "protocol": float64(1),
			"user": "ea", "pass": "pw", "name": "gomql5-ea-t3"}
	}
	if err := CheckConnect(good(), "ea", "pw"); err != nil {
		t.Fatalf("good CONNECT: %v", err)
	}
	for name, c := range map[string]struct {
		k    string
		v    any
		want string
	}{
		"wrong pass":      {"pass", "nope", "pass=nope"},
		"no user":         {"user", nil, "user=<nil>"},
		"lang":            {"lang", "go", "lang=go"},
		"protocol 0":      {"protocol", float64(0), "protocol=0"},
		"verbose":         {"verbose", true, "verbose=true"},
		"pedantic":        {"pedantic", true, "pedantic=true"},
		"protocol string": {"protocol", "1", "protocol=1"},
	} {
		m := good()
		if c.v == nil {
			delete(m, c.k)
		} else {
			m[c.k] = c.v
		}
		err := CheckConnect(m, "ea", "pw")
		if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ErrContract) {
			t.Errorf("%s: got %v, want a contract error containing %q", name, err, c.want)
		}
	}
}

// eaClient plays the client side of a NATS-over-TCP handshake against
// Handshake: it reads INFO, writes connect, reads PONG, then writes after.
func eaClient(t *testing.T, addr, connect, after string) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		br := bufio.NewReader(nc)
		if l, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(l, "INFO ") {
			return
		}
		if _, err := nc.Write([]byte(connect)); err != nil {
			return
		}
		if l, err := br.ReadString('\n'); err != nil || l != "PONG\r\n" {
			return
		}
		_, _ = nc.Write([]byte(after))
	}()
	return nc
}

func pubHello(h Hello) string {
	b, _ := json.Marshal(h)
	return fmt.Sprintf("PUB %s %d\r\n%s\r\n", HelloSubject(h.Node), len(b), b)
}

func TestHandshake(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const connect = `CONNECT {"verbose":false,"pedantic":false,"lang":"mql5","protocol":1,"user":"ea","pass":"pw"}` + "\r\nPING\r\n"
	h := goodHello()
	h.Transport = TransportTCP
	subs := "SUB gomql5.t3.rpc 1\r\nSUB gomql5.discover 2\r\n"
	for _, c := range []struct {
		name, connect, after, want string
	}{
		{"good", connect, subs + pubHello(h), ""},
		{"hello before the SUBs", connect, "SUB gomql5.t3.rpc 1\r\n" + pubHello(h) + "SUB gomql5.discover 2\r\n", "hello published before both SUBs"},
		{"bad CONNECT", strings.Replace(connect, `"mql5"`, `"go"`, 1), subs + pubHello(h), "CONNECT: lang=go"},
		{"CONNECT not JSON", "CONNECT {\r\nPING\r\n", subs + pubHello(h), "CONNECT is not JSON"},
		{"hello for another transport", connect, subs + pubHello(goodHello()), `transport "nats-ws"`},
		{"other PUB before the hello", connect, subs + "PUB x 0\r\n\r\n" + pubHello(h), "unexpected PUB x"},
		{"protocol error", connect, "SUB\r\n", "protocol error from the EA"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			nc := eaClient(t, s.TCPAddr().String(), c.connect, c.after)
			defer nc.Close()
			conn, err := s.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			sess, err := Handshake(ctx, conn, Opts{User: "ea", Pass: "pw", Node: "t3"})
			if c.want == "" {
				if err != nil || sess.Hello.Session != h.Session || sess.RPCSid != "1" || sess.DiscSid != "2" {
					t.Fatalf("good handshake: %v %+v", err, sess)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ErrContract) {
				t.Fatalf("got %v, want a contract error containing %q", err, c.want)
			}
		})
	}
	// A connection that just ends is not a contract violation.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	nc, err := net.Dial("tcp", s.TCPAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	nc.Close()
	_, err = Handshake(ctx, conn, Opts{Node: "t3"})
	if err == nil || errors.Is(err, ErrContract) {
		t.Fatalf("closed connection: %v (want an error that is not ErrContract)", err)
	}
}

// wsConn upgrades a client connection and returns the server side.
func wsConn(t *testing.T, ctx context.Context, s *Server) (net.Conn, *bufio.Reader, *Conn) {
	t.Helper()
	nc, err := net.Dial("tcp", s.WSAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = nc.SetReadDeadline(time.Now().Add(20 * time.Second)) // a bound, not synchronisation
	if _, err := nc.Write([]byte(goodUpgrade)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(nc)
	head := SwitchingProtocols("dGhlIHNhbXBsZSBub25jZQ==")
	got := make([]byte, len(head))
	if _, err := io.ReadFull(br, got); err != nil || !bytes.Equal(got, head) {
		t.Fatalf("101 head %q %v", got, err)
	}
	c, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return nc, br, c
}

// The frame checks in Conn.read: a client frame that is unmasked, a text
// frame or one with reserved bits must reach the scenario as a contract
// error, before the NATS bytes it carries.
func TestClientFrameChecks(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rsv := clientFrame(true, OpBinary, []byte("PING\r\n"))
	rsv[0] |= 0x40
	for _, c := range []struct {
		name  string
		frame []byte
		want  string
	}{
		{"unmasked", Frame(true, OpBinary, []byte("PING\r\n")), "unmasked client frame"},
		{"text", clientFrame(true, OpText, []byte("PING\r\n")), "text frame"},
		{"reserved bits", rsv, "reserved bits 4 set"},
		{"unknown opcode", clientFrame(true, 0x3, nil), "unknown opcode 3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			nc, _, conn := wsConn(t, ctx, s)
			defer nc.Close()
			defer conn.Close()
			if _, err := nc.Write(c.frame); err != nil {
				t.Fatal(err)
			}
			sess := &Session{C: conn}
			e, err := sess.Next(ctx)
			if err == nil || e.Kind != KindError || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ErrContract) {
				t.Fatalf("got %s %v, want a contract error containing %q", e, err, c.want)
			}
		})
	}
	// A good frame is not flagged.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	nc, _, conn := wsConn(t, ctx, s)
	defer nc.Close()
	defer conn.Close()
	if _, err := nc.Write(clientFrame(true, OpBinary, []byte("PING\r\n"))); err != nil {
		t.Fatal(err)
	}
	if e, err := (&Session{C: conn}).Next(ctx); err != nil || e.Kind != KindPing {
		t.Fatalf("good frame: %s %v", e, err)
	}
}

// Quiet passes only valid heartbeat hellos of the connection's session: a
// second reply between two heartbeats, a hello that is not JSON, names
// another session or node, and back-to-back hellos when a beat is set fail.
func TestQuiet(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const sess = "0123456789abcdef0123456789abcdef"
	pub := func(subject, data string) string { return fmt.Sprintf("PUB %s %d\r\n%s\r\n", subject, len(data), data) }
	helloOf := func(node, session string) string {
		return pub(HelloSubject(node), fmt.Sprintf(`{"type":"hello","proto":1,"node":%q,"session":%q,"transport":"nats-tcp","heartbeat_ms":1000}`, node, session))
	}
	hello := helloOf("t3", sess)
	for _, c := range []struct {
		name, in, want string
		beat           time.Duration
		contract       bool
	}{
		{"hellos only", "PING\r\n" + hello + hello, "", 0, false},
		{"reply between hellos", hello + pub("_INBOX.x.1", "{}") + hello, "unexpected publish: PUB _INBOX.x.1", 0, true},
		{"oversized hello", pub(HelloSubject("t3"), strings.Repeat("x", 513)) + hello + hello, "exceeds max_payload 512", 0, true},
		{"hello not JSON", pub(HelloSubject("t3"), "{}x") + hello, "heartbeat hello is not JSON", 0, true},
		{"hello of another session", hello + helloOf("t3", strings.Repeat("1", 32)), "names session 11111111111111111111111111111111, the connection's is " + sess, 0, true},
		{"hello of another node", helloOf("t4", sess) + hello, "unexpected publish: PUB gomql5.hello.t4", 0, true},
		{"hello naming another node on the node's subject", pub(HelloSubject("t3"), `{"type":"hello","proto":1,"node":"t4","session":"`+sess+`","transport":"nats-tcp","heartbeat_ms":1000}`) + hello,
			`heartbeat hello: node "t4" (want "t3")`, 0, true},
		{"hello on the subject without node", pub(SubjHello, `{"type":"hello","proto":1,"node":"t3","session":"`+sess+`","transport":"nats-tcp","heartbeat_ms":1000}`) + hello,
			`unexpected publish: PUB gomql5.hello ""`, 0, true},
		{"hellos back to back", hello + hello, "heartbeat hello", time.Second, false},
		{"hello without heartbeat_ms", pub(HelloSubject("t3"), `{"type":"hello","proto":1,"node":"t3","session":"`+sess+`","transport":"nats-tcp"}`) + hello,
			"heartbeat hello: no heartbeat_ms", 0, true},
		{"heartbeat_ms not the beat", hello + hello, "heartbeat hello: heartbeat_ms 1000 (want 2000, InpHeartbeatMs)", 2 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			nc, err := net.Dial("tcp", s.TCPAddr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			conn, err := s.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetMaxPayload(512)
			if _, err := nc.Write([]byte(c.in)); err != nil {
				t.Fatal(err)
			}
			err = (&Session{C: conn, Hello: Hello{Node: "t3", Session: sess}, Beat: c.beat}).Quiet(ctx, 2)
			if c.want == "" {
				if err != nil {
					t.Fatalf("Quiet: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ErrContract) != c.contract {
				t.Fatalf("got %v, want an error containing %q (contract violation: %v)", err, c.want, c.contract)
			}
		})
	}
}

// CheckBeat accepts a gap within [0.75, 1.25] x the beat (plus BeatSlack)
// and nothing outside it.
func TestCheckBeat(t *testing.T) {
	const beat = 2 * time.Second
	for _, c := range []struct {
		gap time.Duration
		ok  bool
	}{
		{beat, true},
		{2013 * time.Millisecond, true}, // the real EA's slowest recorded beat
		{beat*3/4 - BeatSlack, true},
		{beat*5/4 + BeatSlack, true},
		{beat*3/4 - BeatSlack - time.Millisecond, false},
		{beat*5/4 + BeatSlack + time.Millisecond, false},
		{beat / 8, false},     // a heartbeat that outruns discover's beat/4 bound
		{beat * 7 / 2, false}, // past Go's 3 x heartbeat timeout
	} {
		if err := CheckBeat(c.gap, beat); (err == nil) != c.ok {
			t.Errorf("CheckBeat(%s, %s) = %v, want ok=%v", c.gap, beat, err, c.ok)
		}
	}
}

// The fault shaping scenarios a and b rely on. Each bound is a lower bound
// that follows from the server's own pauses: the last byte cannot be written
// before (n-1) gaps after the first, and the first is written after t0.
func TestFaultShaping(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	head := SwitchingProtocols("dGhlIHNhbXBsZSBub25jZQ==")

	t.Run("upgrade trickle", func(t *testing.T) {
		const gap = 3 * time.Millisecond
		s.SetUpgradeTrickle(gap)
		defer s.SetUpgradeTrickle(0)
		nc, err := net.Dial("tcp", s.WSAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		_ = nc.SetReadDeadline(time.Now().Add(20 * time.Second))
		t0 := time.Now()
		if _, err := nc.Write([]byte(goodUpgrade)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(head))
		_, err = io.ReadFull(nc, got)
		d := time.Since(t0)
		if c, err := s.Next(ctx); err == nil {
			c.Close()
		}
		if err != nil || !bytes.Equal(got, head) {
			t.Fatalf("101 head %q %v", got, err)
		}
		if want := time.Duration(len(head)-1) * gap; d < want {
			t.Fatalf("101 head of %d bytes arrived in %s, want >= %s: not trickled", len(head), d, want)
		}
	})

	t.Run("upgrade extra", func(t *testing.T) {
		extra := Frame(true, OpBinary, Info(1<<20, true))
		s.SetUpgradeExtra(extra)
		defer s.SetUpgradeExtra(nil)
		nc, err := net.Dial("tcp", s.WSAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		if _, err := nc.Write([]byte(goodUpgrade)); err != nil {
			t.Fatal(err)
		}
		c, err := s.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// Everything the server sent before it handed over the connection.
		_ = nc.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, _ := io.ReadAll(io.LimitReader(nc, int64(len(head)+len(extra))))
		end := bytes.Index(got, []byte("\r\n\r\n")) + 4
		if end != len(head) || !bytes.Equal(got[end:], extra) {
			t.Fatalf("after the head (%d bytes): %q, want the frame %q", end, got[end:], extra)
		}
	})

	t.Run("Session.Write trickle", func(t *testing.T) {
		const gap = 2 * time.Millisecond
		nc, br, c := wsConn(t, ctx, s)
		defer nc.Close()
		defer c.Close()
		b := Info(1<<20, true)
		n := len(c.Wrap(b))
		type read struct {
			f   WSFrame
			err error
			at  time.Time
		}
		done := make(chan read, 1)
		t0 := time.Now()
		go func() {
			f, err := ReadFrame(br, 1<<20)
			done <- read{f, err, time.Now()}
		}()
		if err := (&Session{C: c}).Write(b, gap); err != nil {
			t.Fatal(err)
		}
		var got read
		select {
		case got = <-done:
		case <-ctx.Done():
			t.Fatal("no frame")
		}
		if got.err != nil || got.f.Op != OpBinary || !bytes.Equal(got.f.Payload, b) {
			t.Fatalf("frame %v %+v", got.err, got.f)
		}
		if d, want := got.at.Sub(t0), time.Duration(n-1)*gap; d < want {
			t.Fatalf("%d framed bytes arrived in %s, want >= %s: not trickled", n, d, want)
		}
	})
}

// eaByeClient plays the EA's bye connection (ByeOnFreshConnection): CONNECT
// with the -bye name, PING, then after the PONG writes `after` and, once the
// flush PING is answered, closes.
func eaByeClient(t *testing.T, addr, after string) (net.Conn, <-chan string) {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 4)
	go func() {
		defer close(got)
		br := bufio.NewReader(nc)
		if _, err := br.ReadString('\n'); err != nil {
			return
		}
		fmt.Fprint(nc, `CONNECT {"verbose":false,"pedantic":false,"name":"gomql5-ea-t3-bye","lang":"mql5","protocol":1,"user":"ea","pass":"pw"}`+"\r\nPING\r\n")
		for i := 0; i < 2; i++ { // the handshake PONG, then the flush PONG
			l, err := br.ReadString('\n')
			if err != nil {
				return
			}
			got <- l
			if i == 0 {
				fmt.Fprint(nc, after+"PING\r\n")
			}
		}
		nc.Close()
	}()
	return nc, got
}

func TestByeConn(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const sess = "0123456789abcdef0123456789abcdef"
	pub := func(subj, data string) string { return fmt.Sprintf("PUB %s %d\r\n%s\r\n", subj, len(data), data) }
	good := `{"node":"t3","session":"` + sess + `"}`
	for _, c := range []struct{ name, after, want string }{
		{"good", pub(ByeSubject("t3"), good), ""},
		{"SUB first", "SUB gomql5.t3.rpc 1\r\n" + pub(ByeSubject("t3"), good), "SUB gomql5.t3.rpc 1 before (or instead of) the bye"},
		{"hello first", pub(HelloSubject("t3"), `{}`) + pub(ByeSubject("t3"), good), "PUB gomql5.hello.t3"},
		{"old subject (no node)", pub(SubjBye, good), `PUB gomql5.bye ""`},
		{"another node's subject", pub(ByeSubject("t4"), good), "PUB gomql5.bye.t4"},
		{"other session", pub(ByeSubject("t3"), `{"node":"t3","session":"ffffffffffffffffffffffffffffffff"}`), "want {\"node\":\"t3\""},
		{"other node", pub(ByeSubject("t3"), `{"node":"t4","session":"`+sess+`"}`), "want {\"node\":\"t3\""},
		{"extra field", pub(ByeSubject("t3"), `{"node":"t3","session":"`+sess+`","token":"x"}`), "want {\"node\":\"t3\""},
		{"not JSON", pub(ByeSubject("t3"), `bye`), "bye is not JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			nc, pongs := eaByeClient(t, s.TCPAddr().String(), c.after)
			defer nc.Close()
			conn, err := s.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			sess0, err := Greet(ctx, conn, Opts{User: "ea", Pass: "pw", Node: "t3"})
			if err != nil {
				t.Fatal(err)
			}
			if sess0.Name() != "gomql5-ea-t3-bye" {
				t.Fatalf("Name() = %q", sess0.Name())
			}
			e, err := ByeConn(ctx, sess0, "t3")
			if err == nil {
				_, err = ParseBye(e.Data, "t3", sess)
			}
			if c.want == "" {
				if err != nil {
					t.Fatalf("good bye: %v", err)
				}
				// The flush PING is answered automatically.
				var ls []string
				for l := range pongs {
					ls = append(ls, l)
				}
				if len(ls) != 2 || ls[1] != "PONG\r\n" {
					t.Fatalf("client read %q, want the handshake PONG and the flush PONG", ls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) || !errors.Is(err, ErrContract) {
				t.Fatalf("got %v, want a contract error containing %q", err, c.want)
			}
		})
	}
}

// Greet with NoPong holds the EA before READY: nothing follows its PING.
func TestGreetNoPong(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	nc, err := net.Dial("tcp", s.TCPAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	conn, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(nc)
	if _, err := nc.Write([]byte(`CONNECT {"verbose":false,"pedantic":false,"lang":"mql5","protocol":1}` + "\r\nPING\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := Greet(ctx, conn, Opts{Node: "t3", NoPong: true}); err != nil {
		t.Fatal(err)
	}
	if l, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(l, "INFO ") {
		t.Fatalf("first line %q %v", l, err)
	}
	conn.Close() // ends the read below: everything after INFO is what Greet sent
	rest, _ := io.ReadAll(br)
	if len(rest) != 0 {
		t.Fatalf("Greet with NoPong sent %q after INFO", rest)
	}
}

// WSDials counts every TCP connection on the WebSocket port, upgraded or not.
func TestWSDials(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	nc, err := net.Dial("tcp", s.TCPAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := s.Next(ctx); err != nil {
		t.Fatal(err)
	}
	if n := s.WSDials(); n != 0 {
		t.Fatalf("a TCP-port connection counted as %d WebSocket dials", n)
	}
	ws, err := net.Dial("tcp", s.WSAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	ws.Close() // no upgrade at all
	for s.WSDials() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("a dial on the WebSocket port was not counted")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Reply rejects a reply PUB that carries a reply subject (replies must not).
func TestReplyRejectsReplySubject(t *testing.T) {
	s, err := Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	body := `{"type":"res","id":1,"ok":true}`
	for _, c := range []struct {
		name, line string
		wantErr    bool
	}{
		{"plain reply", "PUB _INBOX.x.1 " + fmt.Sprint(len(body)) + "\r\n" + body + "\r\n", false},
		{"reply with reply subject", "PUB _INBOX.x.1 r.2 " + fmt.Sprint(len(body)) + "\r\n" + body + "\r\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			nc, err := net.Dial("tcp", s.TCPAddr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer nc.Close()
			conn, err := s.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := nc.Write([]byte(c.line)); err != nil {
				t.Fatal(err)
			}
			_, _, err = (&Session{C: conn}).Reply(ctx, "_INBOX.x.1")
			if !c.wantErr {
				if err != nil {
					t.Fatalf("Reply: %v", err)
				}
				return
			}
			if err == nil || !errors.Is(err, ErrContract) || !strings.Contains(err.Error(), "reply subject") {
				t.Fatalf("got %v, want a contract error about the reply subject", err)
			}
		})
	}
}
