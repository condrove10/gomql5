package main

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// These tests run the probe against the fake EAs. They prove each check
// passes on a correct EA and fails on the EA faults the real-terminal run
// (scripts/e2e.sh --check) is there to catch; the compiled EA itself is
// only exercised by that run.

const node = "e2e"

// tickData is a tick event payload (object form, as the EA sends it).
var tickData = map[string]any{"symbol": "EURUSD", "time": 1724457539, "bid": 1.11921,
	"ask": 1.11936, "time_msc": 1724457539558, "flags": 6}

// rates returns n bars in the wire form, one minute apart (or all at the
// same time with flat).
func rates(n int, flat bool) [][]any {
	out := make([][]any, n)
	for i := range out {
		t := 1677761580 + 60*i
		if flat {
			t = 1677761580
		}
		out[i] = []any{t, 1.05123, 1.05234, 1.05012, 1.05111, 123, 7, 0}
	}
	return out
}

// bigRates is about 1.4 MB on the wire: over the 1 MiB the large check wants.
const bigRates = 28000

func baseConfig() config {
	return config{Symbol: "EURUSD", AcceptWait: 5 * time.Second, TickWait: 5 * time.Second,
		LargeCount: bigRates, LargeMinBytes: 1<<20 + 1, LargeTimeout: 5 * time.Second,
		LargeWait: 5 * time.Second, LargeRetry: 10 * time.Millisecond,
		ReconnectWait: 5 * time.Second, QuietHellos: 3, DiscoverWithin: time.Second}
}

func runProbe(t *testing.T, p *probe) (string, error) {
	t.Helper()
	var out bytes.Buffer
	p.out = &out
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := p.run(ctx)
	if err != nil {
		t.Logf("probe: %v\n%s", err, out.String())
	}
	return out.String(), err
}

func wantFail(t *testing.T, err error, check, substr string) {
	t.Helper()
	var ce *checkError
	if !errors.As(err, &ce) || ce.check != check || !strings.Contains(err.Error(), substr) {
		t.Fatalf("err = %v, want a %q failure containing %q", err, check, substr)
	}
}

// --- direct transport ----------------------------------------------------

// directEA starts a mt5.Server and a FakeEA that answers subscribe_ticks with
// a tick event and copy_rates_from_pos with rateFn.
func directEA(t *testing.T, rateFn mt5test.Handler) (*mt5.Server, *mt5test.FakeEA) {
	t.Helper()
	return directEAMax(t, 0, rateFn)
}

// directEAMax is directEA with the EA's MAX_FRAME (FakeEA.MaxFrame). Each
// setup runs on the FakeEA before it dials.
func directEAMax(t *testing.T, maxFrame int, rateFn mt5test.Handler, setup ...func(*mt5test.FakeEA)) (*mt5.Server, *mt5test.FakeEA) {
	t.Helper()
	srv, err := mt5.Listen("127.0.0.1:0", mt5.Config{Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := mt5test.New("tok")
	ea.MaxFrame = maxFrame
	ea.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) {
		if err := ea.SendEvent("tick", tickData); err != nil {
			return nil, &protocol.Error{Code: -1, Message: err.Error()}
		}
		return true, nil
	}
	ea.Handlers[mt5.MethodCopyRatesFromPos] = rateFn
	for _, f := range setup {
		f(ea)
	}
	if err := ea.Dial(srv.Addr().String()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })
	return srv, ea
}

func ratesHandler(n int) mt5test.Handler {
	return func(map[string]any) (any, *protocol.Error) { return rates(n, false), nil }
}

func countMethod(reqs []map[string]any, method string) int {
	n := 0
	for _, r := range reqs {
		if r["method"] == method {
			n++
		}
	}
	return n
}

func TestLargeDirect(t *testing.T) {
	srv, ea := directEA(t, ratesHandler(bigRates))
	cfg := baseConfig()
	cfg.Large = true
	out, err := runProbe(t, &probe{cfg: cfg, acc: srv})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"EA test connected", "\ntick EURUSD ", "large: ok EURUSD M1 count=28000: 28000 bars, ", "ping ok", "probe: ok\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := ea.Requests(); countMethod(got, mt5.MethodCopyRatesFromPos) != 1 {
		t.Errorf("copy_rates_from_pos sent %d times, want 1", countMethod(got, mt5.MethodCopyRatesFromPos))
	}
}

// The EA answers with less than LargeMinBytes until its history is loaded.
func TestLargeRetriesShortResult(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv, _ := directEA(t, func(map[string]any) (any, *protocol.Error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return rates(10, false), nil
		}
		return rates(bigRates, false), nil
	})
	cfg := baseConfig()
	cfg.Large = true
	out, err := runProbe(t, &probe{cfg: cfg, acc: srv})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(attempt 2)") || !strings.Contains(out, "large: attempt 1: result only ") {
		t.Fatalf("want a retry after a short result:\n%s", out)
	}
}

func TestLargeFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		h      mt5test.Handler
		substr string
		calls  int // copy_rates_from_pos requests, 0 = do not check
	}{
		// A response that never reaches 1 MiB (e.g. MAX_FRAME or max_payload
		// lowered, or the history gone): fails after LargeWait.
		{"short", ratesHandler(100), "result only", 0},
		// The quadratic builder: the answer does not come within LargeTimeout,
		// and a timeout is not retried.
		{"slow", func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }, "context deadline exceeded", 1},
		// The EA's "response too large" error is final.
		{"too large", func(map[string]any) (any, *protocol.Error) {
			return nil, &protocol.Error{Code: -1, Message: "response too large: maximum payload exceeded"}
		}, "response too large", 1},
		{"not increasing", func(map[string]any) (any, *protocol.Error) { return rates(bigRates, true), nil }, "not after bar 0", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, ea := directEA(t, tc.h)
			cfg := baseConfig()
			// LargeWait leaves room for retries, so a final failure that were
			// retried shows in the request count; only "short" waits it out.
			cfg.Large = true
			if tc.name == "short" {
				cfg.LargeWait = 200 * time.Millisecond
			}
			if tc.name == "slow" {
				cfg.LargeTimeout = 300 * time.Millisecond
			}
			_, err := runProbe(t, &probe{cfg: cfg, acc: srv})
			wantFail(t, err, "large", tc.substr)
			if n := countMethod(ea.Requests(), mt5.MethodCopyRatesFromPos); tc.calls > 0 && n != tc.calls {
				t.Errorf("copy_rates_from_pos sent %d times, want %d", n, tc.calls)
			}
		})
	}
}

// An EA with MAX_FRAME below the response (GoBridge.mq5 HandleMessage)
// answers with E_FAIL "response too large: <n> bytes": the large check fails
// on it at once, well before LargeTimeout, and does not ask again.
func TestLargeDirectTooLarge(t *testing.T) {
	srv, ea := directEAMax(t, 1<<20, ratesHandler(bigRates))
	cfg := baseConfig()
	cfg.Large = true
	cfg.LargeTimeout = 10 * time.Second
	start := time.Now()
	_, err := runProbe(t, &probe{cfg: cfg, acc: srv})
	took := time.Since(start)
	wantFail(t, err, "large", "mt5 error -1: response too large: ")
	if !regexp.MustCompile(`response too large: \d+ bytes$`).MatchString(err.Error()) {
		t.Errorf("err = %v, want the EA's %q message", err, mt5test.DirectTooLarge)
	}
	if took > cfg.LargeTimeout/4 {
		t.Errorf("failed after %v, want well before LargeTimeout %v", took, cfg.LargeTimeout)
	}
	if n := countMethod(ea.Requests(), mt5.MethodCopyRatesFromPos); n != 1 {
		t.Errorf("copy_rates_from_pos sent %d times, want 1", n)
	}
}

// -large-refused: the EA's "response too large" error is the pass.
func TestLargeRefused(t *testing.T) {
	srv, ea := directEAMax(t, 1<<20, ratesHandler(bigRates))
	cfg := baseConfig()
	cfg.Large, cfg.LargeRefused = true, true
	cfg.LargeTimeout = 10 * time.Second
	start := time.Now()
	out, err := runProbe(t, &probe{cfg: cfg, acc: srv})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^large: ok refused EURUSD M1 count=28000: "response too large: \d+ bytes" in \d+\.\d\ds \(attempt 1\); ping ok$`).MatchString(out) {
		t.Errorf("no refused large line:\n%s", out)
	}
	if took > cfg.LargeTimeout/4 {
		t.Errorf("passed after %v, want well before LargeTimeout %v", took, cfg.LargeTimeout)
	}
	if n := countMethod(ea.Requests(), mt5.MethodCopyRatesFromPos); n != 1 {
		t.Errorf("copy_rates_from_pos sent %d times, want 1", n)
	}
}

func TestLargeRefusedFails(t *testing.T) {
	refused := func(map[string]any) (any, *protocol.Error) {
		return nil, &protocol.Error{Code: protocol.ErrCodeFail, Message: "response too large: 5000000 bytes"}
	}
	for _, tc := range []struct {
		name     string
		maxFrame int
		h        mt5test.Handler
		ping     func(ea *mt5test.FakeEA) mt5test.Handler // nil: FakeEA's ping
		substr   string
	}{
		// The old EA: SendFrame refuses the response and nothing comes back.
		{"dropped", 0, func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }, nil, "context deadline exceeded"},
		// MAX_FRAME is not below the response after all.
		{"whole result", 0, ratesHandler(bigRates), nil, "byte result, want the EA's \"response too large: \" error"},
		// Another E_FAIL error is not the refusal.
		{"other error", 0, func(map[string]any) (any, *protocol.Error) {
			return nil, &protocol.Error{Code: -1, Message: "result too large for the terminal"}
		}, nil, "result too large for the terminal"},
		// The refusal text under another code is not the EA's E_FAIL refusal.
		{"refusal text, code -2", 0, func(map[string]any) (any, *protocol.Error) {
			return nil, &protocol.Error{Code: protocol.ErrCodeInvalidParams, Message: "response too large: 1 bytes"}
		}, nil, "mt5 error -2: response too large: 1 bytes"},
		// The refusal comes back, but the connection does not answer after it.
		{"ping swallowed", 0, refused, func(*mt5test.FakeEA) mt5test.Handler {
			return func(map[string]any) (any, *protocol.Error) { return nil, mt5test.NoReply }
		}, "ping after the refused response: mt5: ping: context deadline exceeded"},
		// The refusal comes back, then the EA drops the connection.
		{"closed after the refusal", 0, refused, func(ea *mt5test.FakeEA) mt5test.Handler {
			return func(map[string]any) (any, *protocol.Error) {
				go ea.Close() // Close waits for the serve loop this handler runs in
				return nil, mt5test.NoReply
			}
		}, "ping after the refused response: mt5: terminal connection closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var setup []func(*mt5test.FakeEA)
			if tc.ping != nil {
				setup = append(setup, func(ea *mt5test.FakeEA) { ea.Handlers["ping"] = tc.ping(ea) })
			}
			srv, ea := directEAMax(t, tc.maxFrame, tc.h, setup...)
			cfg := baseConfig()
			cfg.Large, cfg.LargeRefused = true, true
			switch tc.name {
			case "dropped":
				cfg.LargeTimeout = 300 * time.Millisecond
			case "ping swallowed":
				cfg.TickWait = 300 * time.Millisecond // the ping's wait
			}
			_, err := runProbe(t, &probe{cfg: cfg, acc: srv})
			wantFail(t, err, "large", tc.substr)
			if n := countMethod(ea.Requests(), mt5.MethodCopyRatesFromPos); n != 1 {
				t.Errorf("copy_rates_from_pos sent %d times, want 1", n)
			}
		})
	}
}

// --- nats transport ------------------------------------------------------

func runNATS(t *testing.T, maxPayload int32) string {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true, MaxPayload: maxPayload})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	return ns.ClientURL()
}

// eaFault is a way the EA can get the reconnect contract wrong.
type eaFault int

const (
	eaOK            eaFault = iota
	eaKeepsSubs             // the new session streams the old subscriptions unasked
	eaNoTickOnRenew         // subscribe_ticks of the new session brings no tick (stale g_sub_last)
	eaSameSession           // reconnects with the old session (as NATSFakeEA across a nats.go reconnect)
	eaGone                  // never comes back
)

// natsEA plays GoBridge.mq5 with InpTransport=nats on top of NATSFakeEA: a
// new session per connection, ticks only for subscribed symbols.
type natsEA struct {
	t     *testing.T
	url   string
	fault eaFault

	mu  sync.Mutex
	cur *mt5test.NATSFakeEA
	gen int
}

func (e *natsEA) connect(session string) {
	e.t.Helper()
	f := mt5test.NewNATS(node)
	if session != "" {
		f.Hello.Session = session
	}
	f.HeartbeatInterval = 50 * time.Millisecond
	e.mu.Lock()
	e.gen++
	renewed := e.gen > 1
	e.mu.Unlock()
	f.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) {
		if !(renewed && e.fault == eaNoTickOnRenew) {
			if err := f.SendEvent("tick", tickData); err != nil {
				return nil, &protocol.Error{Code: -1, Message: err.Error()}
			}
		}
		return true, nil
	}
	f.Handlers[mt5.MethodCopyRatesFromPos] = ratesHandler(bigRates)
	if err := f.Connect(e.url); err != nil {
		e.t.Fatal(err)
	}
	e.mu.Lock()
	e.cur = f
	e.mu.Unlock()
	if renewed && e.fault == eaKeepsSubs {
		if err := f.SendEvent("tick", tickData); err != nil {
			e.t.Error(err)
		}
	}
}

// drop is the probe's Disrupt: the connection goes (no bye, as when the
// server restarts) and, unless eaGone, the EA connects again.
func (e *natsEA) drop(context.Context) error {
	e.mu.Lock()
	old := e.cur
	e.mu.Unlock()
	session := old.Hello.Session
	old.Close()
	switch e.fault {
	case eaGone:
	case eaSameSession:
		e.connect(session)
	default:
		e.connect("")
	}
	return nil
}

func (e *natsEA) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cur != nil {
		e.cur.Close()
	}
}

func natsProbe(t *testing.T, maxPayload int32, fault eaFault, hb time.Duration) *probe {
	t.Helper()
	url := runNATS(t, maxPayload)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	srv, err := natsbridge.NewServer(nc, natsbridge.Config{HeartbeatTimeout: hb})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ea := &natsEA{t: t, url: url, fault: fault}
	ea.connect("")
	t.Cleanup(ea.close)
	cfg := baseConfig()
	cfg.Disrupt, cfg.DisruptDesc = ea.drop, "fake EA reconnect"
	return &probe{cfg: cfg, acc: srv, nc: nc}
}

func TestReconnect(t *testing.T) {
	p := natsProbe(t, 0, eaOK, 0)
	p.cfg.Reconnect = true
	out, err := runProbe(t, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NATS node=e2e session=", "reconnect: disrupt: fake EA reconnect\n", "reconnect: disrupt done\n",
		"\nreconnect: tick EURUSD ", "reconnect: ok node=e2e session ", "old terminal: mt5: terminal connection closed; no tick in 3 hellos", "probe: ok\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestReconnectFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  eaFault
		hb     time.Duration // natsbridge HeartbeatTimeout (0: default)
		substr string
	}{
		{"EA keeps tick subscriptions", eaKeepsSubs, 0, "before Go subscribed"},
		{"no tick after resubscribing", eaNoTickOnRenew, 0, "no EURUSD tick within"},
		// The same session after the drop is a heartbeat: the old Terminal
		// stays open (heartbeat timeout 6s > ReconnectWait).
		{"same session", eaSameSession, 0, "still open"},
		// The heartbeat timeout closes the old Terminal; nothing replaces it.
		{"EA never returns", eaGone, 200 * time.Millisecond, "no new session within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := natsProbe(t, 0, tc.fault, tc.hb)
			p.cfg.Reconnect, p.cfg.ReconnectWait, p.cfg.TickWait = true, 2*time.Second, time.Second
			_, err := runProbe(t, p)
			wantFail(t, err, "reconnect", tc.substr)
		})
	}
}

func TestReconnectDisruptError(t *testing.T) {
	p := natsProbe(t, 0, eaOK, 0)
	p.cfg.Reconnect = true
	p.cfg.Disrupt = func(context.Context) error { return errors.New("docker: no such container") }
	_, err := runProbe(t, p)
	wantFail(t, err, "reconnect", "no such container")
}

// Over NATS the large response needs a server max_payload above it, as
// docker/nats/nats.conf sets (32 MiB); nats-server's 1 MB default loses it.
func TestLargeNATS(t *testing.T) {
	t.Run("max_payload 32 MiB", func(t *testing.T) {
		p := natsProbe(t, 32<<20, eaOK, 0)
		p.cfg.Large = true
		out, err := runProbe(t, p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "large: ok EURUSD M1 count=28000: 28000 bars") {
			t.Fatalf("no large ok line:\n%s", out)
		}
	})
	t.Run("default max_payload", func(t *testing.T) {
		p := natsProbe(t, 0, eaOK, 0)
		p.cfg.Large, p.cfg.LargeTimeout = true, 500*time.Millisecond
		_, err := runProbe(t, p)
		wantFail(t, err, "large", "copy_rates_from_pos")
	})
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		{"-checks", "large,bogus"},
		{"-large-refused"},
		{"-checks", "reconnect", "-transport", "nats", "-disrupt", "true", "-large-refused"},
		{"-checks", "reconnect"},
		{"-checks", "reconnect", "-transport", "nats"},
		{"-transport", "grpc"},
	} {
		var out, errb bytes.Buffer
		if rc := realMain(args, &out, &errb); rc != 2 {
			t.Errorf("%v: exit %d, want 2 (stdout %q stderr %q)", args, rc, out.String(), errb.String())
		}
	}
}
