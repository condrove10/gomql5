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

// Hello is the EA's announcement on gomql5.hello (docs/protocol.md, "NATS
// transport").
type Hello struct {
	Type      string  `json:"type"`
	Proto     int     `json:"proto"`
	EAVersion string  `json:"ea_version"`
	Node      string  `json:"node"`
	Session   string  `json:"session"`
	Transport string  `json:"transport"`
	Token     *string `json:"token"`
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

// Subjects (docs/protocol.md).
const (
	SubjHello    = "gomql5.hello"
	SubjDiscover = "gomql5.discover"
	SubjBye      = "gomql5.bye"
)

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
}

// Opts says how the handshake is played.
type Opts struct {
	MaxPayload int           // announced in INFO (0 = 1 MiB)
	ShortInfo  bool          // send InfoShort instead of Info (fewer bytes to trickle)
	InfoSent   bool          // INFO already went out (Server.SetUpgradeExtra)
	Trickle    time.Duration // >0: INFO and PONG go out one byte per write
	User, Pass string        // expected in CONNECT
	Node       string        // expected node id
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
	if o.MaxPayload == 0 {
		o.MaxPayload = 1 << 20
	}
	s := &Session{C: c, MaxPayload: o.MaxPayload}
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
	if err := s.Write([]byte("PONG\r\n"), o.Trickle); err != nil {
		return s, fmt.Errorf("PONG: %w", err)
	}
	for s.RPCSid == "" || s.DiscSid == "" || s.Hello.Session == "" {
		e, err := s.Until(ctx, "SUB rpc, SUB discover and the first hello", func(e Event) bool {
			return e.Kind == KindSub || e.Kind == KindPub
		})
		if err != nil {
			return s, err
		}
		switch {
		case e.Kind == KindSub && e.Subject == RPCSubject(o.Node):
			s.RPCSid = e.Sid
		case e.Kind == KindSub && e.Subject == SubjDiscover:
			s.DiscSid = e.Sid
		case e.Kind == KindPub && e.Subject == SubjHello:
			if s.RPCSid == "" || s.DiscSid == "" {
				return s, Contractf("hello published before both SUBs")
			}
			if err := json.Unmarshal(e.Data, &s.Hello); err != nil {
				return s, Contractf("hello is not JSON: %v (%q)", err, e.Data)
			}
			s.HelloSize = e.Size
			if err := CheckHello(s.Hello, o.Node, c.Transport); err != nil {
				return s, err
			}
		default:
			return s, Contractf("unexpected %s before the first hello", e)
		}
	}
	c.SetAutoPong(true)
	return s, nil
}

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

// CheckHello checks a hello against the contract.
func CheckHello(h Hello, node, transport string) error {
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

// Quiet reads until n more hellos have arrived (the EA's heartbeat is the
// clock) and fails on any PUB that is not a hello, such as a second reply.
func (s *Session) Quiet(ctx context.Context, n int) error {
	for got := 0; got < n; {
		e, err := s.Until(ctx, fmt.Sprintf("%d heartbeat hellos", n), func(e Event) bool { return e.Kind == KindPub })
		if err != nil {
			return err
		}
		if e.Subject != SubjHello {
			return Contractf("unexpected publish: %s", e)
		}
		got++
	}
	return nil
}
