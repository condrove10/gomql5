package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/condrove10/gomql5/tools/fakenats/natsfake"
)

// fakeEA plays the EA's side of a NATS-over-TCP connection: handshake, the
// two SUBs, a hello carrying extra JSON fields, then `hellos` more hellos.
// When closeAfterInfo is set it hangs up as soon as INFO arrives instead.
func fakeEA(t *testing.T, addr, session, extra string, hellos int, closeAfterInfo bool) net.Conn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		br := bufio.NewReader(nc)
		if _, err := br.ReadString('\n'); err != nil || closeAfterInfo {
			nc.Close()
			return
		}
		fmt.Fprintf(nc, "CONNECT {\"verbose\":false,\"pedantic\":false,\"lang\":\"mql5\",\"protocol\":1,\"user\":\"ea\",\"pass\":\"pw\"}\r\nPING\r\n")
		if l, err := br.ReadString('\n'); err != nil || l != "PONG\r\n" {
			return
		}
		hello := fmt.Sprintf(`{"type":"hello","proto":1,"node":"t3","session":%q,"transport":"nats-tcp"%s}`, session, extra)
		pub := fmt.Sprintf("PUB gomql5.hello %d\r\n%s\r\n", len(hello), hello)
		fmt.Fprint(nc, "SUB gomql5.t3.rpc 1\r\nSUB gomql5.discover 2\r\n"+pub+strings.Repeat(pub, hellos))
	}()
	return nc
}

// syncBuf is the runner's output, read by the test while setup writes it;
// wrote gets a token after each write.
type syncBuf struct {
	mu    sync.Mutex
	b     bytes.Buffer
	wrote chan struct{}
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.wrote <- struct{}{}:
	default:
	}
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testRunner(t *testing.T) (*runner, *syncBuf) {
	t.Helper()
	srv, err := natsfake.Listen("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	out := &syncBuf{wrote: make(chan struct{}, 1)}
	return &runner{srv: srv, out: out, cfg: config{node: "t3", user: "ea", pass: "pw",
		step: 10 * time.Second, first: 20 * time.Second, settle: 20 * time.Second, heartbeat: 100 * time.Millisecond}}, out
}

const (
	sess1 = "11111111111111111111111111111111"
	sess2 = "22222222222222222222222222222222"
)

// startSetup runs setup on the first connection (from first) and returns
// either its result or, if setup notes a retry first, nil.
func startSetup(t *testing.T, r *runner, out *syncBuf) (done chan *result, retried bool) {
	t.Helper()
	done = make(chan *result, 1)
	go func() { done <- r.setup(context.Background()) }()
	deadline := time.After(30 * time.Second)
	for {
		if strings.Contains(out.String(), "waiting for another") {
			return done, true
		}
		select {
		case res := <-done:
			done <- res
			return done, strings.Contains(out.String(), "waiting for another")
		case <-out.wrote:
		case <-deadline:
			t.Fatalf("setup neither returned nor retried; output:\n%s", out)
		}
	}
}

func wait(t *testing.T, done chan *result, out *syncBuf) *result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(30 * time.Second):
		t.Fatalf("setup did not return; output:\n%s", out)
		return nil
	}
}

// A contract violation on the first connection fails setup at once; it is
// not turned into a note while a later connection passes.
func TestSetupContractNotRetried(t *testing.T) {
	r, out := testRunner(t)
	addr := r.srv.TCPAddr().String()
	defer fakeEA(t, addr, sess1, `,"token":"secret"`, 3, false).Close()
	done, retried := startSetup(t, r, out)
	if retried {
		// Give setup the good connection it is waiting for, so that the
		// failure below shows what the retry hides.
		defer fakeEA(t, addr, sess2, "", 3, false).Close()
	}
	res := wait(t, done, out)
	if retried || res.OK || !strings.Contains(res.Error, "hello carries a token") || !strings.Contains(out.String(), "FAIL setup") {
		t.Fatalf("retried=%v, setup ok=%v error %q; want FAIL setup on the token at once; output:\n%s", retried, res.OK, res.Error, out)
	}
}

// A connection that ends during the handshake (the terminal invalidating a
// socket while the allow-list is confirmed) is retried.
func TestSetupRetriesClosedConnection(t *testing.T) {
	r, out := testRunner(t)
	addr := r.srv.TCPAddr().String()
	defer fakeEA(t, addr, sess1, "", 3, true).Close()
	done, retried := startSetup(t, r, out)
	if !retried {
		res := wait(t, done, out)
		t.Fatalf("setup returned without a retry: ok=%v %q; output:\n%s", res.OK, res.Error, out)
	}
	defer fakeEA(t, addr, sess2, "", 3, false).Close()
	if res := wait(t, done, out); !res.OK || !strings.Contains(out.String(), "ok   setup") {
		t.Fatalf("setup ok=%v error %q; output:\n%s", res.OK, res.Error, out)
	}
}

func TestGap(t *testing.T) {
	if upgradeHeadLen != 129 {
		t.Fatalf("101 head is %d bytes", upgradeHeadLen)
	}
	limit := time.Duration(trickleBudget * float64(eaWSHandshake))
	for _, gap := range []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 50 * time.Millisecond} {
		hg := headGap(gap)
		if hg > gap || time.Duration(upgradeHeadLen)*hg > limit {
			t.Errorf("headGap(%s) = %s: the head takes %s, budget %s", gap, hg, time.Duration(upgradeHeadLen)*hg, limit)
		}
	}
	if hg := headGap(20 * time.Millisecond); hg != 20*time.Millisecond {
		t.Errorf("headGap(20ms) = %s, want 20ms (it fits)", hg)
	}
	for gap, ok := range map[time.Duration]bool{
		30 * time.Millisecond: true, 50 * time.Millisecond: true,
		10 * time.Millisecond: false, 51 * time.Millisecond: false, time.Second: false,
	} {
		if err := checkGap(gap); (err == nil) != ok {
			t.Errorf("checkGap(%s) = %v, want ok=%v", gap, err, ok)
		}
	}
	var out bytes.Buffer
	if rc := run([]string{"-gap", "60ms", "-tcp", "127.0.0.1:0", "-ws", "127.0.0.1:0", "-first", "1ms"}, &out); rc != 2 {
		t.Fatalf("run -gap 60ms: rc %d, want 2; output:\n%s", rc, out.String())
	}
}

// results.json round trip keeps the facts checklog reads.
func TestResultFacts(t *testing.T) {
	r := &runner{out: &bytes.Buffer{}, cur: &result{ID: "e"}}
	at := time.Date(2026, 12, 10, 22, 26, 17, 26e6, time.FixedZone("CET", 3600))
	r.factTime("end_fin", at)
	b, _ := json.Marshal(r.cur)
	var back result
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	got, err := factTime(back, "end_fin")
	if err != nil || !got.Equal(at) {
		t.Fatalf("factTime: %v %v, want %v", got, err, at)
	}
}
