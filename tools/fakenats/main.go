// Command fakenats is a scripted fake NATS server that the real, compiled
// GoBridge EA connects to (scripts/fakenats-ea.sh, `make fakenats-ea`, runs
// both in containers).
// It plays fault scenarios over NATS-on-TCP and NATS-on-WebSocket and checks
// the EA's behaviour from what arrives on the wire:
//
//	a  INFO, PONG and MSG split at every byte boundary (ws and tcp)
//	b  101 head and INFO in one write; MSG split across WebSocket continuation frames
//	c  server PING gets PONG (NATS and WebSocket level)
//	d  -ERR 'Authorization Violation': reconnect with backoff, no tight loop
//	e  server closes the socket: reconnect with a new session hello
//	f  WebSocket upgrade refused (HTTP 400): fallback to nats-tcp
//	g  rpc with a reply subject gets exactly one reply with the same id
//	h  tiny max_payload: error reply instead of an oversized PUB
//
// Usage:
//
//	fakenats run [-only a,c] [-out DIR] ...   play the scenarios, print ok/FAIL lines
//	fakenats checklog -results DIR/results.json LOG...   check the EA's Experts log (MQL5/Logs/*.log)
//
// Exit status 1 when a check fails, 2 on bad usage.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/condrove10/gomql5/tools/fakenats/natsfake"
)

// The EA's deadlines and poll period that scenario a's trickling has to fit
// (TestEAConstants pins them to mql5/):
const (
	// Ws.mqh WS_HANDSHAKE_MS: from the TCP connect to the end of the 101 head.
	eaWSHandshake = 5 * time.Second
	// Nats.mqh NATS_TIMEOUT_MS: per step, INFO after the upgrade (or the TCP
	// connect), then PONG after CONNECT.
	eaNATSStep = 5 * time.Second
	// GoBridge.mq5 InpTimerMs: the EA reads at most once per period, so a
	// trickle gap above it puts each byte in a read of its own.
	eaTimer = 10 * time.Millisecond
	// A trickled step may use this share of the EA deadline that bounds it.
	trickleBudget = 0.6
)

// upgradeHeadLen is the length of every 101 head (the Accept value is
// always 28 characters).
var upgradeHeadLen = len(natsfake.SwitchingProtocols("dGhlIHNhbXBsZSBub25jZQ=="))

// headGap is the gap for trickling the 101 head: gap, cut down so that the
// whole head takes at most trickleBudget of WS_HANDSHAKE_MS.
func headGap(gap time.Duration) time.Duration {
	return min(gap, time.Duration(trickleBudget*float64(eaWSHandshake))/time.Duration(upgradeHeadLen))
}

// checkGap rejects a -gap that would not split the bytes across the EA's
// reads, or under which the trickled INFO (scenario a, framed short INFO)
// would not fit in trickleBudget of NATS_TIMEOUT_MS.
func checkGap(gap time.Duration) error {
	if gap <= eaTimer {
		return fmt.Errorf("-gap %s: must be longer than the EA's poll period (InpTimerMs %s)", gap, eaTimer)
	}
	info := len(natsfake.Frame(true, natsfake.OpBinary, natsfake.InfoShort(1<<20)))
	if limit := time.Duration(trickleBudget * float64(eaNATSStep)); time.Duration(info)*gap > limit {
		return fmt.Errorf("-gap %s: the %d-byte trickled INFO would take %s, more than %s of the EA's NATS_TIMEOUT_MS %s",
			gap, info, time.Duration(info)*gap, limit, eaNATSStep)
	}
	return nil
}

type config struct {
	tcp, ws       string
	node          string
	user, pass    string
	only          string
	out           string
	gap           time.Duration // pause after each trickled byte
	step          time.Duration // deadline for one step
	first         time.Duration // deadline for the EA's first connection
	reconnect     time.Duration // the EA's InpReconnectMs
	reconnectWait time.Duration // deadline for a reconnect
	settle        time.Duration // how long setup retries failed handshakes
	heartbeat     time.Duration // the EA's InpHeartbeatMs
}

// result is one scenario's outcome, written to results.json.
type result struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	OK     bool      `json:"ok"`
	Error  string    `json:"error,omitempty"`
	Notes  []string  `json:"notes,omitempty"`
	Millis int64     `json:"ms"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	// Sessions are the hello sessions the scenario accepted, with their
	// transport ("<session> <transport>"); checklog finds them in the EA log.
	Sessions []string `json:"sessions,omitempty"`
	// Facts are values checklog compares with the EA log (e.g. max_payload).
	Facts map[string]string `json:"facts,omitempty"`
}

type runner struct {
	cfg   config
	srv   *natsfake.Server
	out   io.Writer
	mu    sync.Mutex
	cur   *result
	trace io.Writer // every event of every connection, for the evidence
	seen  []*natsfake.Session
	conns []*natsfake.Conn
}

func (r *runner) notef(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.Notes = append(r.cur.Notes, msg)
	}
	fmt.Fprintf(r.out, "     %s: %s\n", r.cur.ID, msg)
}

func (r *runner) track(c *natsfake.Conn) { r.conns = append(r.conns, c) }

func (r *runner) addSession(session, transport string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.Sessions = append(r.cur.Sessions, session+" "+transport)
	}
}

func (r *runner) fact(k, v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		if r.cur.Facts == nil {
			r.cur.Facts = map[string]string{}
		}
		r.cur.Facts[k] = v
	}
}

func (r *runner) record(s *natsfake.Session) {
	if s != nil {
		r.seen = append(r.seen, s)
	}
}

// flushTrace writes the events the scenario read, per connection.
func (r *runner) flushTrace(id string) {
	if r.trace == nil {
		return
	}
	for _, s := range r.seen {
		fmt.Fprintf(r.trace, "== %s connection %d %s opened %s\n", id, s.C.ID, s.C.Transport, s.C.Opened.Format("15:04:05.000"))
		for _, e := range s.Seen {
			fmt.Fprintf(r.trace, "%s %s\n", e.At.Format("15:04:05.000"), e)
		}
	}
	r.seen = nil
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: fakenats run|checklog [flags] (see the package doc)")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		os.Exit(run(os.Args[2:], os.Stdout))
	case "checklog":
		os.Exit(checklog(os.Args[2:], os.Stdout))
	default:
		fmt.Fprintf(os.Stderr, "fakenats: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}

func run(args []string, stdout io.Writer) int {
	var cfg config
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.StringVar(&cfg.tcp, "tcp", ":4222", "NATS TCP listen address")
	fs.StringVar(&cfg.ws, "ws", ":8080", "NATS WebSocket listen address")
	fs.StringVar(&cfg.node, "node", "t3", "the EA's node id (GOBRIDGE_NODE)")
	fs.StringVar(&cfg.user, "user", "ea", "user the EA must send in CONNECT")
	fs.StringVar(&cfg.pass, "pass", "", "password the EA must send in CONNECT (FAKENATS_PASS if empty)")
	fs.StringVar(&cfg.only, "only", "", "comma-separated scenario ids (default: all, in the fixed order g,c,b,a,e,d,f,h)")
	fs.StringVar(&cfg.out, "out", "", "directory for results.json and events.log")
	fs.DurationVar(&cfg.gap, "gap", 30*time.Millisecond, "pause after each trickled byte (scenario a): above the EA's InpTimerMs (10ms); "+
		"the framed INFO (59 bytes) must fit in 60% of NATS_TIMEOUT_MS (5s), so at most 50ms; "+
		"the 101 head (129 bytes) uses a shorter gap if needed to fit in 60% of WS_HANDSHAKE_MS (5s)")
	fs.DurationVar(&cfg.step, "step", 15*time.Second, "deadline for one step")
	fs.DurationVar(&cfg.first, "first", 10*time.Minute, "deadline for the EA's first connection (terminal start, allow-list)")
	fs.DurationVar(&cfg.settle, "settle", 3*time.Minute, "after the EA's first connection, how long setup waits for one complete handshake")
	fs.DurationVar(&cfg.reconnect, "reconnect", 2*time.Second, "the EA's InpReconnectMs")
	fs.DurationVar(&cfg.heartbeat, "heartbeat", 2*time.Second, "the EA's InpHeartbeatMs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if cfg.pass == "" {
		cfg.pass = os.Getenv("FAKENATS_PASS")
	}
	cfg.reconnectWait = cfg.reconnect + 3*cfg.step
	if err := checkGap(cfg.gap); err != nil {
		fmt.Fprintln(os.Stderr, "fakenats:", err)
		return 2
	}
	todo, err := pick(cfg.only)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakenats:", err)
		return 2
	}
	srv, err := natsfake.Listen(cfg.tcp, cfg.ws)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakenats:", err)
		return 1
	}
	defer srv.Close()
	r := &runner{cfg: cfg, srv: srv, out: stdout}
	srv.Logf = func(format string, a ...any) { fmt.Fprintf(stdout, "     server: "+format+"\n", a...) }
	if cfg.out != "" {
		if f, err := os.Create(filepath.Join(cfg.out, "events.log")); err == nil {
			defer f.Close()
			r.trace = f
		}
	}
	fmt.Fprintf(stdout, "fakenats: tcp %s, ws %s, node %q, scenarios %s; waiting up to %s for the EA\n",
		srv.TCPAddr(), srv.WSAddr(), cfg.node, ids(todo), cfg.first)

	ctx := context.Background()
	setup := r.setup(ctx)
	results := []result{*setup}
	fails := 0
	switch {
	case setup.Error == "no connection from the EA":
		writeResults(cfg.out, results)
		return 1
	case !setup.OK:
		fails++
	}

	for _, sc := range todo {
		res := &result{ID: sc.id, Title: sc.title, Start: time.Now().UTC()}
		r.mu.Lock()
		r.cur = res
		r.mu.Unlock()
		t0 := time.Now()
		err := sc.run(ctx, r)
		res.Millis = time.Since(t0).Milliseconds()
		res.End = time.Now().UTC()
		for _, c := range r.conns {
			c.Close()
		}
		r.conns = nil
		r.flushTrace(sc.id)
		if err != nil {
			fails++
			res.Error = err.Error()
			fmt.Fprintf(stdout, "FAIL %s: %s: %v\n", sc.id, sc.title, err)
		} else {
			res.OK = true
			fmt.Fprintf(stdout, "ok   %s: %s (%.1fs)\n", sc.id, sc.title, float64(res.Millis)/1000)
		}
		results = append(results, *res)
	}
	writeResults(cfg.out, results)
	if fails > 0 {
		fmt.Fprintf(stdout, "fakenats: %d of %d checks FAILED\n", fails, len(todo)+1)
		return 1
	}
	fmt.Fprintf(stdout, "fakenats: all %d scenarios ok\n", len(todo))
	return 0
}

// setup waits for the EA's first connection and one complete handshake.
// The first complete handshake proves the EA is up. It is held for a few
// heartbeats, so that the container's allow-list helper sees an established
// connection and stops clicking. While that helper confirms the allow-list,
// the terminal can invalidate a socket the EA has just opened (error 5270),
// so a handshake that fails because the connection ended or a step timed out
// is retried for -settle after the first connection; each failure is noted.
// A contract violation (natsfake.ErrContract) is never retried: it fails
// setup at once.
func (r *runner) setup(ctx context.Context) *result {
	cfg, stdout := r.cfg, r.out
	setup := &result{ID: "setup", Title: "first connection from the EA", Start: time.Now().UTC()}
	r.mu.Lock()
	r.cur = setup
	r.mu.Unlock()
	fctx, cancel := context.WithTimeout(ctx, cfg.first)
	defer cancel()
	for n := 0; ; n++ {
		c, err := r.srv.Next(fctx)
		if err != nil {
			if n == 0 {
				fmt.Fprintf(stdout, "FAIL setup: no connection from the EA within %s\n", cfg.first)
				setup.Error, setup.End = "no connection from the EA", time.Now().UTC()
				return setup
			}
			break // setup.Error holds the last handshake failure
		}
		if n == 0 {
			fmt.Fprintf(stdout, "fakenats: first connection from the EA (%s) at %s\n", c.Transport, c.Opened.Format("15:04:05.000"))
			var settle context.CancelFunc
			fctx, settle = context.WithTimeout(fctx, cfg.settle)
			defer settle()
		}
		r.track(c)
		s, err := r.handshake(ctx, c, 0, 0)
		if err == nil {
			err = r.quiet(ctx, s, 3)
		}
		c.Close()
		r.conns = nil
		setup.Error = errString(err)
		if err == nil {
			break
		}
		if errors.Is(err, natsfake.ErrContract) {
			setup.Error = fmt.Sprintf("connection %d: %v (a contract violation: not retried)", c.ID, err)
			break
		}
		r.notef("connection %d: %v; waiting for another", c.ID, err)
	}
	r.flushTrace("setup")
	setup.End = time.Now().UTC()
	if setup.Error != "" {
		fmt.Fprintf(stdout, "FAIL setup: %s\n", setup.Error)
	} else {
		setup.OK = true
		fmt.Fprintf(stdout, "ok   setup: %s\n", setup.Title)
	}
	return setup
}

func pick(only string) ([]scenario, error) {
	if only == "" {
		return scenarios, nil
	}
	want := map[string]bool{}
	for _, id := range strings.Split(only, ",") {
		id = strings.TrimSpace(id)
		found := false
		for _, sc := range scenarios {
			found = found || sc.id == id
		}
		if !found {
			return nil, fmt.Errorf("unknown scenario %q", id)
		}
		want[id] = true
	}
	var out []scenario
	for _, sc := range scenarios {
		if want[sc.id] {
			out = append(out, sc)
		}
	}
	return out, nil
}

func ids(scs []scenario) string {
	var s []string
	for _, sc := range scs {
		s = append(s, sc.id)
	}
	return strings.Join(s, ",")
}

func writeResults(dir string, res []result) {
	if dir == "" {
		return
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "results.json"), append(b, '\n'), 0o644)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
