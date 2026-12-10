package natsfake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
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
		"unknown op":        "HELLO\r\n",
		"payload no CRLF":   "PUB a 2\r\nabXY",
		"bad size":          "PUB a -1\r\n",
		"long control line": strings.Repeat("x", MaxControlLine+1),
		"SUB fields":        "SUB a\r\n",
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
