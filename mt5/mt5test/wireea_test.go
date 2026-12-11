package mt5test

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/condrove10/gomql5/protocol"
)

// The handshake and CONNECT a WireEA sends match the MQL5 sources.
func TestWireEAMatchesMQL5Source(t *testing.T) {
	ws := readSrc(t, "../../mql5/Include/GoBridge/Ws.mqh")
	nats := readSrc(t, "../../mql5/Include/GoBridge/Nats.mqh")

	// The decoder limits are the MQL5 defines (TestWireEADecoderLimits
	// shows each one is enforced).
	for _, d := range []struct {
		src, name string
		got       int64
	}{
		{nats, "NATS_MAX_CONTROL", natsMaxControl},
		{nats, "NATS_DEFAULT_MAX_PAYLOAD", natsDefaultMaxPL},
		{ws, "WS_MAX_FRAME", wsMaxFrame},
		{ws, "WS_MAX_HEAD", wsMaxHead},
	} {
		ms := regexp.MustCompile(`(?m)^#define `+d.name+`\s+(\d+)\b`).FindAllStringSubmatch(d.src, -1)
		if len(ms) != 1 {
			t.Errorf("%d #define %s found, want 1", len(ms), d.name)
			continue
		}
		if ms[0][1] != strconv.FormatInt(d.got, 10) {
			t.Errorf("WireEA %s = %d, MQL5 #define %s", d.name, d.got, ms[0][1])
		}
	}

	// Ws.mqh Connect builds the request in one block, from the request line
	// to StrToBytes: every line of it must be the request line, one strict
	// req+="Name: value\r\n"; header line, or the last of those with the
	// blank line. Anything else fails, so a header added in another style
	// (e.g. an Origin) cannot slip past the comparison below.
	const reqLine = `string req="GET "+path+" HTTP/1.1\r\n";`
	start, end := strings.Index(ws, reqLine), strings.Index(ws, "StrToBytes(req")
	if start < 0 || end < start || strings.Count(ws, reqLine) != 1 || !strings.Contains(nats, `m_ws.Connect(host,port,"/",timeout_ms)`) {
		t.Fatal("Ws.mqh request line changed")
	}
	headRe := regexp.MustCompile(`^req\+="([A-Za-z-]+): ([^"\\]*|"\+[^;]*\+")\\r\\n(\\r\\n)?";$`)
	var mqlHeads []string
	ended := false
	for _, l := range strings.Split(ws[start+len(reqLine):end], "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "" || l == "uchar b[];" || l == "int n=":
			continue
		case ended:
			t.Fatalf("Ws.mqh request block: %q after the terminating blank line", l)
		}
		m := headRe.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("Ws.mqh request block: %q is not a req+=\"Name: value\\r\\n\"; line", l)
		}
		v := m[2]
		if strings.HasPrefix(v, `"+`) { // computed (Host, Sec-WebSocket-Key)
			v = ""
		}
		mqlHeads = append(mqlHeads, m[1]+": "+v)
		ended = m[3] != ""
	}
	if !ended || strings.Count(ws[start:end], `\r\n`) != len(mqlHeads)+2 {
		t.Fatalf("Ws.mqh request block: %d header lines %q, terminator found %v", len(mqlHeads), mqlHeads, ended)
	}
	if len(mqlHeads) != 5 {
		t.Fatalf("found %d header lines in Ws.mqh: %q", len(mqlHeads), mqlHeads)
	}

	srv := newScripted(t)
	w := NewWire("n1", "ea", "p\"w\\")
	errc := make(chan error, 1)
	go func() { errc <- w.Connect("127.0.0.1", srv.port, 1) }()
	c := srv.accept(t)
	raw, err := c.r.ReadString('\n')
	if err != nil || raw != "GET / HTTP/1.1\r\n" {
		t.Fatalf("request line %q, %v", raw, err)
	}
	var got []string
	key := ""
	for {
		l, err := c.r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if l == "\r\n" {
			break
		}
		l = strings.TrimSuffix(l, "\r\n")
		k, v, _ := strings.Cut(l, ": ")
		switch k {
		case "Host":
			if v != "127.0.0.1:"+strconv.Itoa(srv.port) {
				t.Errorf("Host %q", v)
			}
			v = ""
		case "Sec-WebSocket-Key":
			if b, err := decodeB64(v); err != nil || len(b) != 16 {
				t.Errorf("key %q is not 16 random bytes", v)
			}
			key, v = v, ""
		}
		got = append(got, k+": "+v)
	}
	if !slices.Equal(got, mqlHeads) {
		t.Fatalf("headers\n got %q\nwant %q (Ws.mqh)", got, mqlHeads)
	}
	c.handshake(t, key)
	c.writeFrame(t, 0x81, []byte(`INFO {"max_payload":2048}`+"\r\n"), false)
	line := string(c.readData(t))
	if line != w.connectLine() {
		t.Fatalf("CONNECT %q, want %q", line, w.connectLine())
	}
	// Nats.mqh SendConnect: the same keys in the same order, the same literals.
	fn := nats[strings.Index(nats, "bool              SendConnect(void)"):]
	fn = fn[:strings.Index(fn, "return SendStr(c);")]
	var mqlKeys []string
	for _, m := range regexp.MustCompile(`\\"([a-z_]+)\\":`).FindAllStringSubmatch(fn, -1) {
		mqlKeys = append(mqlKeys, m[1])
	}
	obj := strings.TrimSuffix(strings.TrimPrefix(line, "CONNECT "), "\r\nPING\r\n")
	var gotKeys []string
	for _, m := range regexp.MustCompile(`"([a-z_]+)":`).FindAllStringSubmatch(obj, -1) {
		gotKeys = append(gotKeys, m[1])
	}
	if !slices.Equal(gotKeys, mqlKeys) {
		t.Fatalf("CONNECT keys %q, Nats.mqh %q", gotKeys, mqlKeys)
	}
	var cm map[string]any
	if err := json.Unmarshal([]byte(obj), &cm); err != nil {
		t.Fatalf("CONNECT object %q: %v", obj, err)
	}
	// Every value that is a literal in Nats.mqh (bool, number, or a string
	// not concatenated with a variable) is compared; the rest must be the
	// four values taken from Open's arguments.
	literal := map[string]bool{}
	for _, m := range regexp.MustCompile(`\\"([a-z_]+)\\":(false|true|-?\d+|\\"[^\\"]*\\")`).FindAllStringSubmatch(fn, -1) {
		literal[m[1]] = true
		want := strings.ReplaceAll(m[2], `\"`, `"`)
		b, _ := json.Marshal(cm[m[1]])
		if string(b) != want {
			t.Errorf("CONNECT %s = %s, Nats.mqh %s", m[1], b, want)
		}
	}
	var computed []string
	for _, k := range mqlKeys {
		if !literal[k] {
			computed = append(computed, k)
		}
	}
	if !slices.Equal(computed, []string{"user", "pass", "name", "version"}) {
		t.Errorf("CONNECT keys without a literal value in Nats.mqh: %q, want user, pass, name, version", computed)
	}
	if cm["user"] != "ea" || cm["pass"] != "p\"w\\" || cm["name"] != "gomql5-ea-n1" || cm["version"] != "test" {
		t.Errorf("CONNECT %v", cm)
	}
	c.writeFrame(t, 0x82, []byte("PONG\r\n"), false)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if w.MaxPayload() != 2048 {
		t.Fatalf("max_payload %d", w.MaxPayload())
	}
	for _, want := range []string{"SUB gomql5.n1.rpc 1\r\n", "SUB gomql5.discover 2\r\n"} {
		if got := string(c.readData(t)); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	hello := string(c.readData(t))
	h, body, _ := strings.Cut(hello, "\r\n")
	if h != "PUB gomql5.hello.n1 "+strconv.Itoa(len(body)-2) || !strings.HasSuffix(body, "}\r\n") ||
		!strings.HasPrefix(body, `{"type":"hello","proto":1,"ea_version":"test","build":5000,"login":12345,"server":"Demo-Server","company":"Test Broker","node":"n1","session":"`) ||
		!strings.HasSuffix(body, `"transport":"nats-ws","heartbeat_ms":2000}`+"\r\n") {
		t.Fatalf("hello %q", hello)
	}
	// GoBridge.mq5 PublishHello: the same keys in the same order.
	ea := readSrc(t, "../../mql5/Experts/GoBridge/GoBridge.mq5")
	ph := ea[strings.Index(ea, "void PublishHello()"):]
	ph = ph[:strings.Index(ph, "w.EndObject();")]
	var eaKeys, helloKeys []string
	for _, m := range regexp.MustCompile(`w\.K[A-Za-z]+\("([a-z_]+)"`).FindAllStringSubmatch(ph, -1) {
		eaKeys = append(eaKeys, m[1])
	}
	for _, m := range regexp.MustCompile(`"([a-z_]+)":`).FindAllStringSubmatch(body, -1) {
		helloKeys = append(helloKeys, m[1])
	}
	if len(eaKeys) == 0 || !slices.Equal(helloKeys, eaKeys) {
		t.Fatalf("hello keys %q, GoBridge.mq5 PublishHello %q", helloKeys, eaKeys)
	}
	// The hello and bye subjects: every GoBridge.mq5 Publish on SUBJ_HELLO or
	// SUBJ_BYE appends "."+g_node, as WireHelloSubject and WireByeSubject do
	// (one NATS user per node may publish only its own node's subjects).
	// natsbridge's TestEAWireMatchesContract also compares them with the Go side.
	for _, s := range []struct{ def, prefix, wire string }{
		{"SUBJ_HELLO", WireSubjectHello, WireHelloSubject("n1")},
		{"SUBJ_BYE", WireSubjectBye, WireByeSubject("n1")},
	} {
		if m := regexp.MustCompile(`(?m)^#define `+s.def+`\s+"([^"]*)"`).FindAllStringSubmatch(ea, -1); len(m) != 1 || m[0][1] != s.prefix {
			t.Errorf("GoBridge.mq5 #define %s %q, WireEA %q", s.def, m, s.prefix)
		}
		if s.wire != s.prefix+".n1" {
			t.Errorf("WireEA %s subject of node n1 %q, want %q", s.def, s.wire, s.prefix+".n1")
		}
		pubs := regexp.MustCompile(`\.Publish\(`+s.def+`([^,]*),`).FindAllStringSubmatch(ea, -1)
		if len(pubs) == 0 {
			t.Errorf("GoBridge.mq5 never publishes on %s", s.def)
		}
		for _, p := range pubs {
			if p[1] != `+"."+g_node` {
				t.Errorf("GoBridge.mq5 publishes on %s%s, want %s+\".\"+g_node (WireEA %s)", s.def, p[1], s.def, s.wire)
			}
		}
	}
	// heartbeat_ms is InpHeartbeatMs, whose default WireEA sends.
	if !regexp.MustCompile(`w\.KLong\("heartbeat_ms",InpHeartbeatMs\)`).MatchString(ph) {
		t.Errorf("GoBridge.mq5 PublishHello does not send InpHeartbeatMs as heartbeat_ms")
	}
	if m := regexp.MustCompile(`input\s+int\s+InpHeartbeatMs\s*=\s*(\d+);`).FindStringSubmatch(ea); m == nil || m[1] != strconv.Itoa(WireHeartbeatMs) {
		t.Errorf("GoBridge.mq5 InpHeartbeatMs default %q, WireHeartbeatMs %d", m, WireHeartbeatMs)
	}
	// The quoted string values in PublishHello must equal what the WireEA
	// sends. type is the only literal, and it must be protocol.TypeHello,
	// or natsbridge rejects every real hello.
	eaLit := map[string]string{}
	for _, m := range regexp.MustCompile(`w\.KStr\("([a-z_]+)","([^"]*)"\)`).FindAllStringSubmatch(ph, -1) {
		eaLit[m[1]] = m[2]
	}
	if want := map[string]string{"type": protocol.TypeHello}; !maps.Equal(eaLit, want) {
		t.Fatalf("PublishHello literals %v, want %v", eaLit, want)
	}
	var hm map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSuffix(body, "\r\n")), &hm); err != nil {
		t.Fatalf("hello %q: %v", body, err)
	}
	for k, v := range eaLit {
		if hm[k] != v {
			t.Errorf("hello %s = %v, GoBridge.mq5 PublishHello %q", k, hm[k], v)
		}
	}
	w.Close()
	srv.close()
}

// Ws.mqh Decode: continuation frames, a ping between fragments, masked
// server frames, frames split across reads; Nats.mqh Parse: a MSG split
// across frames, server PING; the close frame is echoed with its code.
func TestWireEADecodesServerFrames(t *testing.T) {
	srv := newScripted(t)
	w := NewWire("n1", "", "")
	w.Handlers["echo"] = func(p map[string]any) (any, *protocol.Error) { return p["s"], nil }
	errc := make(chan error, 1)
	go func() { errc <- w.Connect("127.0.0.1", srv.port, 1) }()
	c := srv.accept(t)
	req, err := http.ReadRequest(c.r)
	if err != nil {
		t.Fatal(err)
	}
	c.handshake(t, req.Header.Get("Sec-WebSocket-Key"))
	info := []byte("INFO {\"server_id\":\"x\",\"max_payload\":1048576}\r\n")
	c.writeFrame(t, 0x01, info[:9], false)       // text, no FIN
	c.writeFrame(t, 0x89, []byte("hb-1"), false) // ping between fragments
	c.writeFrame(t, 0x00, info[9:20], true)      // continuation, masked
	c.writeFrame(t, 0x80, info[20:], false)      // final continuation
	if got := c.readFrame(t); got.op != 0xA || string(got.data) != "hb-1" {
		t.Fatalf("pong %+v", got)
	}
	if !strings.HasPrefix(string(c.readData(t)), "CONNECT {") {
		t.Fatal("no CONNECT")
	}
	c.writeFrame(t, 0x82, []byte("+OK\r\nPONG\r\n"), false)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	for range 3 { // SUB, SUB, PUB hello
		c.readData(t)
	}
	if err := w.WaitWSPings(1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	payload := `{"type":"req","id":7,"method":"echo","s":"Grüße €"}`
	msg := []byte("MSG gomql5.n1.rpc 1 _INBOX.r.1 " + strconv.Itoa(len(payload)) + "\r\n" + payload + "\r\nPING\r\n")
	// One frame written in pieces (split header), then the rest as a
	// fragmented message whose boundary falls inside a UTF-8 sequence.
	cut := strings.Index(string(msg), "ü") + 1
	f := frame(0x02, msg[:cut], true)
	for i := range f {
		if _, err := c.c.Write(f[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	c.writeFrame(t, 0x00, msg[cut:], false)
	reply := string(c.readData(t))
	wantBody := `{"type":"res","id":7,"ok":true,"result":"Grüße €"}` // GoBridge.mq5 Respond
	if reply != "PUB _INBOX.r.1 "+strconv.Itoa(len(wantBody))+"\r\n"+wantBody+"\r\n" {
		t.Fatalf("reply %q", reply)
	}
	if got := string(c.readData(t)); got != "PONG\r\n" {
		t.Fatalf("got %q, want PONG", got)
	}
	if err := w.WaitServerPings(1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	c.writeFrame(t, 0x88, []byte{0x03, 0xE9, 'b', 'y', 'e'}, false) // close 1001
	if got := c.readFrame(t); got.op != 0x8 || !bytes.Equal(got.data, []byte{0x03, 0xE9}) {
		t.Fatalf("close echo %+v", got)
	}
	select {
	case <-w.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("connection still open after the server's close frame")
	}
	if !strings.Contains(w.Err().Error(), "server closed the connection (1001 bye)") || w.CloseCode() != 1001 {
		t.Fatalf("err %v, code %d", w.Err(), w.CloseCode())
	}
	w.Close()
	srv.close()
}

// Ws.mqh Decode and Nats.mqh Parse limits: each bad input ends the
// connection with the EA's error; a protocol line of exactly
// NATS_MAX_CONTROL bytes, with or without its CRLF yet, is still accepted.
func TestWireEADecoderLimits(t *testing.T) {
	// The MQL5 values, written out so that a wrong WireEA constant cannot
	// move the test along with it (TestWireEAMatchesMQL5Source compares
	// the constants with the defines).
	const maxLine, maxFrame = 4096, 64 << 20 // NATS_MAX_CONTROL, WS_MAX_FRAME
	// long is a -ERR line of n bytes, without its CRLF.
	long := func(n int) []byte {
		return append([]byte("-ERR '"), bytes.Repeat([]byte("x"), n-6)...)
	}
	over := []byte{0x82, 127}
	over = binary.BigEndian.AppendUint64(over, maxFrame+1)
	for _, tc := range []struct {
		name string
		raw  []byte
		want string
	}{
		{"reserved bit", frame(0xC2, []byte("PING\r\n"), false), "ws: reserved bits set"},
		{"ping of 126 bytes", frame(0x89, bytes.Repeat([]byte("p"), 126), false), "ws: bad control frame"},
		{"ping without FIN", frame(0x09, []byte("p"), false), "ws: bad control frame"},
		{"frame over 64 MiB", over, "ws: frame of 67108865 bytes exceeds 67108864"},
		{"line over 4096 bytes, no CRLF yet", frame(0x82, long(maxLine+1), false), "protocol line too long"},
		{"line over 4096 bytes", frame(0x82, append(long(maxLine+1), "\r\n"...), false), "protocol line too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScripted(t)
			w := NewWire("n1", "", "")
			c := connectScripted(t, srv, w)
			if _, err := c.c.Write(tc.raw); err != nil {
				t.Fatal(err)
			}
			select {
			case <-w.Done():
			case <-time.After(10 * time.Second):
				t.Fatalf("connection still open, want %q", tc.want)
			}
			if err := w.Err(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			w.Close()
			srv.close()
		})
	}
	t.Run("line of 4096 bytes", func(t *testing.T) {
		srv := newScripted(t)
		w := NewWire("n1", "", "")
		c := connectScripted(t, srv, w)
		line := long(maxLine)
		c.writeFrame(t, 0x82, line, false) // no CRLF yet: still a partial line
		c.writeFrame(t, 0x82, []byte("\r\nPING\r\n"), false)
		if f, err := readClientFrame(c.r); err != nil || f.op != 0x2 || string(f.data) != "PONG\r\n" {
			t.Fatalf("got %+v, %v; want PONG (WireEA error: %v)", f, err, w.Err())
		}
		if errs := w.ServerErrors(); len(errs) != 1 || errs[0] != string(line[5:]) {
			t.Fatalf("server errors %d %.40q", len(errs), errs)
		}
		w.Close()
		srv.close()
	})
}

// connectScripted connects w to srv and plays the server up to the hello.
func connectScripted(t *testing.T, srv *scripted, w *WireEA) *scriptedConn {
	t.Helper()
	errc := make(chan error, 1)
	go func() { errc <- w.Connect("127.0.0.1", srv.port, 1) }()
	c := srv.accept(t)
	req, err := http.ReadRequest(c.r)
	if err != nil {
		t.Fatal(err)
	}
	c.handshake(t, req.Header.Get("Sec-WebSocket-Key"))
	c.writeFrame(t, 0x81, []byte("INFO {\"max_payload\":1048576}\r\n"), false)
	if !strings.HasPrefix(string(c.readData(t)), "CONNECT {") {
		t.Fatal("no CONNECT")
	}
	c.writeFrame(t, 0x82, []byte("PONG\r\n"), false)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	for range 3 { // SUB, SUB, PUB hello
		c.readData(t)
	}
	return c
}

// Ws.mqh ParseHandshake: a response it refuses makes the EA fall back to TCP
// (here a closed port, so Connect fails and Fallback says why).
func TestWireEARejectsBadHandshake(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().(*net.TCPAddr).Port
	l.Close()
	ok := func(key string) string {
		return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + WSAccept(key) + "\r\n"
	}
	for _, tc := range []struct {
		name string
		resp func(key string) string
		want string
	}{
		{"accept mismatch", func(key string) string {
			return strings.Replace(ok(key), WSAccept(key), WSAccept(key+"x"), 1) + "\r\n"
		}, "Sec-WebSocket-Accept mismatch"},
		{"extension chosen", func(key string) string {
			return ok(key) + "Sec-WebSocket-Extensions: permessage-deflate\r\n\r\n"
		}, "server chose extensions 'permessage-deflate'"},
		{"status 400", func(string) string { return "HTTP/1.1 400 Bad Request\r\n\r\n" }, "unexpected status 'HTTP/1.1 400 Bad Request'"},
		{"no upgrade header", func(key string) string {
			return strings.Replace(ok(key), "Upgrade: websocket\r\n", "", 1) + "\r\n"
		}, "missing Upgrade/Connection headers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newScripted(t)
			w := NewWire("n1", "", "")
			errc := make(chan error, 1)
			go func() { errc <- w.Connect("127.0.0.1", srv.port, closed) }()
			c := srv.accept(t)
			req, err := http.ReadRequest(c.r)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(c.c, tc.resp(req.Header.Get("Sec-WebSocket-Key"))); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-errc:
				if err == nil {
					w.Close()
					t.Fatal("connected after a bad handshake")
				}
			case <-time.After(20 * time.Second): // Connect gives up on its own after 10 s
				t.Fatal("Connect did not return")
			}
			if !strings.Contains(w.Fallback(), tc.want) {
				t.Fatalf("fallback %q, want %q", w.Fallback(), tc.want)
			}
			srv.close()
		})
	}
}

func readSrc(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// scripted is a one-connection WebSocket server driven step by step by a test.
type scripted struct {
	l    net.Listener
	port int
}

type scriptedConn struct {
	c net.Conn
	r *bufio.Reader
}

type wsFrame struct {
	op   byte
	fin  bool
	data []byte
}

func newScripted(t *testing.T) *scripted {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return &scripted{l: l, port: l.Addr().(*net.TCPAddr).Port}
}

func (s *scripted) close() { s.l.Close() }

func (s *scripted) accept(t *testing.T) *scriptedConn {
	t.Helper()
	c, err := s.l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second)) // bounds every read and write below
	return &scriptedConn{c: c, r: bufio.NewReader(c)}
}

func (c *scriptedConn) handshake(t *testing.T, key string) {
	t.Helper()
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + WSAccept(key) + "\r\n\r\n"
	if _, err := io.WriteString(c.c, resp); err != nil {
		t.Fatal(err)
	}
}

// frame builds a server frame; b0 is FIN|opcode.
func frame(b0 byte, data []byte, masked bool) []byte {
	f := []byte{b0}
	m := byte(0)
	if masked {
		m = 0x80
	}
	switch n := len(data); {
	case n > 65535:
		f = append(f, m|127)
		f = binary.BigEndian.AppendUint64(f, uint64(n))
	case n > 125:
		f = append(f, m|126)
		f = binary.BigEndian.AppendUint16(f, uint16(n))
	default:
		f = append(f, m|byte(n))
	}
	if masked {
		key := []byte{0x11, 0x22, 0x33, 0x44}
		f = append(f, key...)
		for i, b := range data {
			f = append(f, b^key[i&3])
		}
		return f
	}
	return append(f, data...)
}

func (c *scriptedConn) writeFrame(t *testing.T, b0 byte, data []byte, masked bool) {
	t.Helper()
	if _, err := c.c.Write(frame(b0, data, masked)); err != nil {
		t.Fatal(err)
	}
}

// readFrame reads one client frame and checks it is masked (RFC 6455 5.3).
func (c *scriptedConn) readFrame(t *testing.T) wsFrame {
	t.Helper()
	f, err := readClientFrame(c.r)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// readData reads one complete binary data message from the client.
func (c *scriptedConn) readData(t *testing.T) []byte {
	t.Helper()
	f := c.readFrame(t)
	if f.op != 0x2 || !f.fin {
		t.Fatalf("frame op %#x fin %v, want one binary frame (Ws.mqh SendBinary)", f.op, f.fin)
	}
	return f.data
}

func readClientFrame(r *bufio.Reader) (wsFrame, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return wsFrame{}, err
	}
	if h[1]&0x80 == 0 {
		return wsFrame{}, errors.New("client frame not masked")
	}
	if h[0]&0x70 != 0 {
		return wsFrame{}, errors.New("reserved bits set")
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return wsFrame{}, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
		if n <= 125 {
			return wsFrame{}, fmt.Errorf("16-bit length %d for a short frame", n)
		}
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return wsFrame{}, err
		}
		n = binary.BigEndian.Uint64(b[:])
		if n <= 65535 {
			return wsFrame{}, fmt.Errorf("64-bit length %d for a short frame", n)
		}
	}
	var key [4]byte
	if _, err := io.ReadFull(r, key[:]); err != nil {
		return wsFrame{}, err
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return wsFrame{}, err
	}
	for i := range data {
		data[i] ^= key[i&3]
	}
	return wsFrame{op: h[0] & 0x0F, fin: h[0]&0x80 != 0, data: data}, nil
}

func decodeB64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
