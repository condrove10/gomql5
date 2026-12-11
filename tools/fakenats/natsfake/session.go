package natsfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Hello is the EA's announcement on gomql5.hello.<node> (docs/protocol.md,
// "NATS transport").
type Hello struct {
	Type      string  `json:"type"`
	Proto     int     `json:"proto"`
	EAVersion string  `json:"ea_version"`
	Login     int64   `json:"login"`
	Node      string  `json:"node"`
	Session   string  `json:"session"`
	Transport string  `json:"transport"`
	Token     *string `json:"token"`
	// HeartbeatMs is InpHeartbeatMs; Go's liveness timeout is 3 x this.
	HeartbeatMs *int `json:"heartbeat_ms"`
}

// Response is an rpc reply.
type Response struct {
	Type   string          `json:"type"`
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Subjects (docs/protocol.md). The EA publishes its hello and bye on
// SubjHello and SubjBye followed by "." and its node (HelloSubject,
// ByeSubject).
const (
	SubjHello    = "gomql5.hello"
	SubjDiscover = "gomql5.discover"
	SubjBye      = "gomql5.bye"
)

// HelloSubject is the subject node publishes its hello on.
func HelloSubject(node string) string { return SubjHello + "." + node }

// ByeSubject is the subject node publishes its bye on.
func ByeSubject(node string) string { return SubjBye + "." + node }

// RPCSubject is the request subject of a node.
func RPCSubject(node string) string { return "gomql5." + node + ".rpc" }

// ErrClosed is returned when the connection ends while a step waits.
var ErrClosed = errors.New("connection closed")

// ErrContract marks an error that is the EA's fault: it broke
// docs/protocol.md, the NATS client protocol or RFC 6455 (bad CONNECT or
// hello, hello before its SUBs, a publish nobody asked for, an oversized PUB,
// a frame the server rejects). Test with errors.Is(err, ErrContract). A
// connection that ended or a deadline is not one: whoever retries a
// connection (setup) may retry those, never these.
var ErrContract = errors.New("contract violation")

type contractError struct{ err error }

func (e contractError) Error() string        { return e.err.Error() }
func (e contractError) Unwrap() error        { return e.err }
func (e contractError) Is(target error) bool { return target == ErrContract }

// Contractf is an error that errors.Is reports as ErrContract.
func Contractf(format string, args ...any) error {
	return contractError{fmt.Errorf(format, args...)}
}

var sessionRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Session is one EA connection as seen by a scenario: the events read so
// far and what the handshake established.
type Session struct {
	C          *Conn
	Seen       []Event
	MaxPayload int
	Connect    map[string]any
	RPCSid     string
	DiscSid    string
	Hello      Hello
	HelloSize  int
	// Beat is the EA's InpHeartbeatMs (Opts.Beat). When set, every hello
	// must carry it as heartbeat_ms, and Quiet checks the spacing of
	// heartbeat hellos (0: any heartbeat_ms of at least 100, no timing
	// check).
	Beat time.Duration
}

// Opts says how the handshake is played.
type Opts struct {
	MaxPayload int           // announced in INFO (0 = 1 MiB)
	ShortInfo  bool          // send InfoShort instead of Info (fewer bytes to trickle)
	InfoSent   bool          // INFO already went out (Server.SetUpgradeExtra)
	Trickle    time.Duration // >0: INFO and PONG go out one byte per write
	User, Pass string        // expected in CONNECT
	Node       string        // expected node id
	NoPong     bool          // stop after the EA's PING: no PONG, no SUB or hello expected
	Beat       time.Duration // the EA's InpHeartbeatMs: Session.Beat
}

// Next reads one event. Protocol errors and a closed connection are errors.
func (s *Session) Next(ctx context.Context) (Event, error) {
	select {
	case e, ok := <-s.C.Events():
		if !ok {
			return Event{Kind: KindClosed}, ErrClosed
		}
		s.Seen = append(s.Seen, e)
		switch e.Kind {
		case KindError:
			return e, Contractf("protocol error from the EA: %s", e.Err)
		case KindClosed:
			return e, fmt.Errorf("%w (%s)", ErrClosed, e.Err)
		}
		return e, nil
	case <-ctx.Done():
		return Event{}, ctx.Err()
	}
}

// Until reads events until pred matches one. A PUB above max_payload is an
// error at once (nats-server would close the connection).
func (s *Session) Until(ctx context.Context, what string, pred func(Event) bool) (Event, error) {
	for {
		e, err := s.Next(ctx)
		if err != nil {
			return e, fmt.Errorf("waiting for %s: %w", what, err)
		}
		if e.Kind == KindPub && e.Err != "" {
			return e, Contractf("waiting for %s: %s (subject %s)", what, e.Err, e.Subject)
		}
		if pred(e) {
			return e, nil
		}
	}
}

// Write sends NATS bytes: whole (one write, one frame), or trickled one
// byte per write when gap > 0 (on a WebSocket: one frame, its bytes trickled).
func (s *Session) Write(b []byte, gap time.Duration) error {
	if gap > 0 {
		return s.C.Trickle(s.C.Wrap(b), gap)
	}
	return s.C.Send(b)
}

// Handshake plays INFO, waits for CONNECT and PING, answers PONG, then waits
// for the EA's two SUBs and its first hello, and checks all of them against
// the contract. Afterwards client PINGs are answered automatically.
func Handshake(ctx context.Context, c *Conn, o Opts) (*Session, error) {
	s, err := Greet(ctx, c, o)
	if err != nil {
		return s, err
	}
	if o.NoPong {
		return s, nil
	}
	return s, s.Announce(ctx, o.Node)
}

// Greet plays the NATS part of the handshake: INFO (unless o.InfoSent),
// CONNECT checked against the contract, the EA's PING and, unless o.NoPong,
// the PONG that makes the EA ready. s.Connect holds the CONNECT options.
func Greet(ctx context.Context, c *Conn, o Opts) (*Session, error) {
	if o.MaxPayload == 0 {
		o.MaxPayload = 1 << 20
	}
	s := &Session{C: c, MaxPayload: o.MaxPayload, Beat: o.Beat}
	c.SetMaxPayload(o.MaxPayload)
	info := Info(o.MaxPayload, o.User != "")
	if o.ShortInfo {
		info = InfoShort(o.MaxPayload)
	}
	if !o.InfoSent {
		if err := s.Write(info, o.Trickle); err != nil {
			return s, fmt.Errorf("INFO: %w", err)
		}
	}
	e, err := s.Until(ctx, "CONNECT", func(e Event) bool { return e.Kind == KindConnect })
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(e.Data, &s.Connect); err != nil {
		return s, Contractf("CONNECT is not JSON: %v (%q)", err, e.Data)
	}
	if err := CheckConnect(s.Connect, o.User, o.Pass); err != nil {
		return s, err
	}
	if _, err := s.Until(ctx, "PING after CONNECT", func(e Event) bool { return e.Kind == KindPing }); err != nil {
		return s, err
	}
	if o.NoPong {
		return s, nil
	}
	if err := s.Write([]byte("PONG\r\n"), o.Trickle); err != nil {
		return s, fmt.Errorf("PONG: %w", err)
	}
	return s, nil
}

// Name is the client name the EA sent in CONNECT.
func (s *Session) Name() string {
	n, _ := s.Connect["name"].(string)
	return n
}

// Announce waits for the EA's two SUBs and its first hello after the PONG and
// checks them; afterwards client PINGs are answered automatically.
func (s *Session) Announce(ctx context.Context, node string) error {
	c := s.C
	for s.RPCSid == "" || s.DiscSid == "" || s.Hello.Session == "" {
		e, err := s.Until(ctx, "SUB rpc, SUB discover and the first hello", func(e Event) bool {
			return e.Kind == KindSub || e.Kind == KindPub
		})
		if err != nil {
			return err
		}
		switch {
		case e.Kind == KindSub && e.Subject == RPCSubject(node):
			s.RPCSid = e.Sid
		case e.Kind == KindSub && e.Subject == SubjDiscover:
			s.DiscSid = e.Sid
		case e.Kind == KindPub && e.Subject == HelloSubject(node):
			if s.RPCSid == "" || s.DiscSid == "" {
				return Contractf("hello published before both SUBs")
			}
			if err := json.Unmarshal(e.Data, &s.Hello); err != nil {
				return Contractf("hello is not JSON: %v (%q)", err, e.Data)
			}
			s.HelloSize = e.Size
			if err := CheckHello(s.Hello, node, c.Transport, s.Beat); err != nil {
				return err
			}
		default:
			return Contractf("unexpected %s before the first hello", e)
		}
	}
	c.SetAutoPong(true)
	return nil
}

// Bye is the payload of gomql5.bye.<node>.
type Bye struct {
	Node    string `json:"node"`
	Session string `json:"session"`
}

// ParseBye decodes a gomql5.bye.<node> payload and checks that it names node and
// session and nothing else.
func ParseBye(data []byte, node, session string) (Bye, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return Bye{}, Contractf("bye is not JSON: %v (%q)", err, data)
	}
	var b Bye
	_ = json.Unmarshal(data, &b)
	if len(m) != 2 || b.Node != node || b.Session != session {
		return b, Contractf("bye %s, want {\"node\":%q,\"session\":%q}", data, node, session)
	}
	return b, nil
}

// ByeConn plays a connection the EA opened only to say bye
// (ByeOnFreshConnection): after the greeting it must publish
// gomql5.bye.<node> at once, with no SUB and no hello first. The bye is
// returned undecoded.
func ByeConn(ctx context.Context, s *Session, node string) (Event, error) {
	s.C.SetAutoPong(true) // the EA flushes with a PING after the bye
	e, err := s.Until(ctx, "the bye", func(e Event) bool { return e.Kind == KindSub || e.Kind == KindPub })
	if err != nil {
		return e, err
	}
	if e.Kind != KindPub || e.Subject != ByeSubject(node) || e.Reply != "" {
		return e, Contractf("bye connection: %s before (or instead of) the bye", e)
	}
	return e, nil
}

// Discover is the MSG Go sends on gomql5.discover to a subscription sid.
func Discover(sid string) []byte { return Msg(SubjDiscover, sid, "", []byte("{}")) }

// CheckConnect checks the CONNECT options the EA must send.
func CheckConnect(m map[string]any, user, pass string) error {
	var bad []string
	want := map[string]any{"verbose": false, "pedantic": false, "lang": "mql5", "protocol": float64(1)}
	if user != "" {
		want["user"], want["pass"] = user, pass
	}
	for k, v := range want {
		if m[k] != v {
			bad = append(bad, fmt.Sprintf("%s=%v (want %v)", k, m[k], v))
		}
	}
	if len(bad) > 0 {
		return Contractf("CONNECT: %s", strings.Join(bad, ", "))
	}
	return nil
}

// CheckHello checks a hello against the contract. beat is the EA's
// InpHeartbeatMs, which the hello must carry as heartbeat_ms; with beat 0
// any heartbeat_ms the EA accepts (at least 100) passes.
func CheckHello(h Hello, node, transport string, beat time.Duration) error {
	var bad []string
	if h.Type != "hello" || h.Proto != 1 {
		bad = append(bad, fmt.Sprintf("type %q proto %d", h.Type, h.Proto))
	}
	if h.Node != node {
		bad = append(bad, fmt.Sprintf("node %q (want %q)", h.Node, node))
	}
	if !sessionRe.MatchString(h.Session) {
		bad = append(bad, fmt.Sprintf("session %q is not 32 hex digits", h.Session))
	}
	if h.Transport != transport {
		bad = append(bad, fmt.Sprintf("transport %q (want %q, the connection's)", h.Transport, transport))
	}
	if h.Token != nil {
		bad = append(bad, "hello carries a token")
	}
	switch ms := h.HeartbeatMs; {
	case ms == nil:
		bad = append(bad, "no heartbeat_ms")
	case beat > 0 && int64(*ms) != beat.Milliseconds():
		bad = append(bad, fmt.Sprintf("heartbeat_ms %d (want %d, InpHeartbeatMs)", *ms, beat.Milliseconds()))
	case *ms < 100:
		bad = append(bad, fmt.Sprintf("heartbeat_ms %d is below 100", *ms))
	}
	if len(bad) > 0 {
		return Contractf("hello: %s", strings.Join(bad, ", "))
	}
	return nil
}

// Request is a MSG on the node's rpc subscription.
func (s *Session) Request(node, reply string, id int64, method string, params string) []byte {
	body := fmt.Sprintf(`{"id":%d,"method":%q%s}`, id, method, params)
	return Msg(RPCSubject(node), s.RPCSid, reply, []byte(body))
}

// Reply waits for the PUB on reply and decodes it.
func (s *Session) Reply(ctx context.Context, reply string) (Response, Event, error) {
	e, err := s.Until(ctx, "reply on "+reply, func(e Event) bool { return e.Kind == KindPub && e.Subject == reply })
	if err != nil {
		return Response{}, e, err
	}
	var r Response
	if err := json.Unmarshal(e.Data, &r); err != nil {
		return r, e, Contractf("reply on %s is not JSON: %v (%.200q)", reply, err, e.Data)
	}
	if e.Reply != "" {
		return r, e, Contractf("reply PUB carries a reply subject %q", e.Reply)
	}
	if r.Type != "res" {
		return r, e, Contractf("reply type %q", r.Type)
	}
	return r, e, nil
}

// BeatSlack widens the heartbeat window of Quiet for timer granularity and
// scheduling (the EA polls every 10 ms; the reader timestamps on arrival).
const BeatSlack = 20 * time.Millisecond

// CheckBeat checks the gap between two hellos against the EA's heartbeat
// period: PublishHello schedules the next one InpHeartbeatMs after the last,
// so the gap must lie in [0.75, 1.25] x beat, widened by BeatSlack. A hello
// that comes early (a heartbeat faster than configured) or late (past it Go's
// 3 x heartbeat liveness timeout comes into reach) fails.
func CheckBeat(gap, beat time.Duration) error {
	lo, hi := beat*3/4-BeatSlack, beat*5/4+BeatSlack
	if gap < lo || gap > hi {
		return fmt.Errorf("heartbeat hello %s after the previous hello, want about InpHeartbeatMs %s (%s to %s)",
			gap.Round(100*time.Microsecond), beat, lo, hi)
	}
	return nil
}

// Quiet reads until n more hellos have arrived (the EA's heartbeat is the
// clock) and fails on any PUB that is not a hello, such as a second reply.
// Each hello must be a valid hello for the connection (CheckHello) naming
// the session of the handshake (s.Hello). When s.Beat is set, each one must
// also come about s.Beat after the previous hello on the connection
// (CheckBeat); a hello the EA sends off schedule (discover) restarts that
// clock, as it does in the EA.
func (s *Session) Quiet(ctx context.Context, n int) error {
	for got := 0; got < n; {
		e, err := s.Until(ctx, fmt.Sprintf("%d heartbeat hellos", n), func(e Event) bool { return e.Kind == KindPub })
		if err != nil {
			return err
		}
		if e.Subject != HelloSubject(s.Hello.Node) {
			return Contractf("unexpected publish: %s", e)
		}
		var h Hello
		if err := json.Unmarshal(e.Data, &h); err != nil {
			return Contractf("heartbeat hello is not JSON: %v (%.200q)", err, e.Data)
		}
		if err := CheckHello(h, s.Hello.Node, s.C.Transport, s.Beat); err != nil {
			return fmt.Errorf("heartbeat %w", err)
		}
		if h.Session != s.Hello.Session {
			return Contractf("heartbeat hello names session %s, the connection's is %s", h.Session, s.Hello.Session)
		}
		if prev, ok := s.prevHello(); ok && s.Beat > 0 {
			if err := CheckBeat(e.At.Sub(prev), s.Beat); err != nil {
				return err
			}
		}
		got++
	}
	return nil
}

// prevHello is the time of the hello before the last event in s.Seen.
func (s *Session) prevHello() (time.Time, bool) {
	for i := len(s.Seen) - 2; i >= 0; i-- {
		if e := s.Seen[i]; e.Kind == KindPub && e.Subject == HelloSubject(s.Hello.Node) {
			return e.At, true
		}
	}
	return time.Time{}, false
}
