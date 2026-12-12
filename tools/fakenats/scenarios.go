package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/condrove10/gomql5/tools/fakenats/natsfake"
)

// A scenario plays one fault against the EA and returns nil when the EA
// behaved as docs/protocol.md requires.
type scenario struct {
	id, title string
	run       func(ctx context.Context, r *runner) error
	opt       bool // runs only when named in -only (needs other terminal inputs)
	noSetup   bool // expects no connection at all: no setup, run on its own
}

var scenarios = []scenario{
	{"g", "rpc with a reply subject gets exactly one reply with the same id", scenarioG, false, false},
	{"c", "server PING gets PONG (NATS and WebSocket level)", scenarioC, false, false},
	{"b", "MSG split across WebSocket continuation frames", scenarioB, false, false},
	{"a", "INFO, PONG and MSG written one byte per write (ws and tcp)", scenarioA, false, false},
	{"e", "server closes the socket: reconnect with a new session hello", scenarioE, false, false},
	{"d", "-ERR 'Authorization Violation': reconnect with backoff, no tight loop", scenarioD, false, false},
	{"f", "WebSocket upgrade refused (HTTP 400): fallback to nats-tcp", scenarioF, false, false},
	{"h", "tiny max_payload: error reply instead of an oversized PUB", scenarioH, false, false},
	{"i", "gomql5.discover gets a hello at once, off the heartbeat schedule, after clearing the tick subscriptions", scenarioI, false, false},
	{"j", "event over max_payload: dropped and logged, the connection stays up", scenarioJ, false, false},
	{"k", "silent server (no PONG, no FIN/RST): the EA's PINGs find it dead, it reconnects", scenarioK, false, false},
	{"y", "bye on OnDeinit: own connection, new connection, none for an unannounced session", scenarioY, false, false},
	{"z", "bye when the terminal shuts down", scenarioZ, false, false},
	{"w", "InpNatsWsPort=0: TCP only, no WebSocket attempt", scenarioW, true, false},
	{"n", "empty InpNode without a login: node 'default', stable", scenarioN, true, false},
	{"v", "invalid InpNode: refused at init, no connection", scenarioV, true, true},
}

// accept waits for the EA's next connection and checks its transport.
func (r *runner) accept(ctx context.Context, want string) (*natsfake.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.reconnectWait)
	defer cancel()
	c, err := r.srv.Next(ctx)
	if err != nil {
		return nil, fmt.Errorf("no connection from the EA within %s: %w", r.cfg.reconnectWait, err)
	}
	r.track(c)
	if want != "" && c.Transport != want {
		var why []string
		for drained := false; !drained; {
			select {
			case f := <-r.srv.Refusals():
				why = append(why, fmt.Sprintf("ws upgrade refused at %s: %s", f.At.Format("15:04:05.000"), f.Err))
			default:
				drained = true
			}
		}
		if len(why) == 0 {
			return c, fmt.Errorf("EA connected over %s, want %s", c.Transport, want)
		}
		return c, fmt.Errorf("EA connected over %s, want %s %v", c.Transport, want, why)
	}
	return c, nil
}

func (r *runner) handshake(ctx context.Context, c *natsfake.Conn, maxPayload int, trickle time.Duration) (*natsfake.Session, error) {
	return r.handshakeOpts(ctx, c, natsfake.Opts{MaxPayload: maxPayload, Trickle: trickle, ShortInfo: trickle > 0})
}

func (r *runner) handshakeOpts(ctx context.Context, c *natsfake.Conn, o natsfake.Opts) (*natsfake.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.step+time.Duration(256)*o.Trickle)
	defer cancel()
	o.User, o.Pass, o.Node, o.Beat = r.cfg.user, r.cfg.pass, r.cfg.node, r.cfg.heartbeat
	s, err := natsfake.Handshake(ctx, c, o)
	r.record(s)
	if err != nil {
		return s, fmt.Errorf("handshake on connection %d (%s): %w", c.ID, c.Transport, err)
	}
	r.notef("connection %d %s: hello session %s, %d bytes", c.ID, c.Transport, s.Hello.Session, s.HelloSize)
	r.addSession(s.Hello.Session, c.Transport)
	return s, nil
}

// call sends one request and waits for its reply.
func (r *runner) call(ctx context.Context, s *natsfake.Session, id int64, method, params, reply string, gap time.Duration) (natsfake.Response, natsfake.Event, error) {
	req := s.Request(r.cfg.node, reply, id, method, params)
	ctx, cancel := context.WithTimeout(ctx, r.cfg.step+time.Duration(len(req)+16)*gap)
	defer cancel()
	if err := s.Write(req, gap); err != nil {
		return natsfake.Response{}, natsfake.Event{}, fmt.Errorf("sending request %d: %w", id, err)
	}
	res, ev, err := s.Reply(ctx, reply)
	if err != nil {
		return res, ev, err
	}
	if res.ID != id {
		return res, ev, fmt.Errorf("reply on %s has id %d, want %d", reply, res.ID, id)
	}
	return res, ev, nil
}

// quiet waits for hellos more heartbeat hellos and nothing else; each must
// come about InpHeartbeatMs after the previous hello (natsfake.CheckBeat).
func (r *runner) quiet(ctx context.Context, s *natsfake.Session, hellos int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(hellos+2)*r.cfg.heartbeat+r.cfg.step)
	defer cancel()
	s.Beat = r.cfg.heartbeat
	return s.Quiet(ctx, hellos)
}

// promptly bounds how long the EA may take to act on something the server
// did (drop a connection after -ERR); well under the EA's 5 s step deadline
// (NATS_TIMEOUT_MS), so waiting for that deadline instead is caught.
const promptly = time.Second

// factTime records t as a fact (RFC 3339, UTC) for checklog.
func (r *runner) factTime(k string, t time.Time) {
	r.fact(k, t.UTC().Format(time.RFC3339Nano))
}

func wantOK(res natsfake.Response) error {
	if !res.OK {
		msg := ""
		if res.Error != nil {
			msg = res.Error.Message
		}
		return fmt.Errorf("reply %d not ok: %s", res.ID, msg)
	}
	return nil
}

// replyFor checks that a reply PUB decodes to an ok response with the given
// id. Scenarios that prove reassembly must use it: a corrupted request still
// gets a reply on the right subject, with another id or an error.
func replyFor(e natsfake.Event, id int64) error {
	var res natsfake.Response
	if err := json.Unmarshal(e.Data, &res); err != nil || res.Type != "res" {
		return fmt.Errorf("reply on %s is not a response: %.200q", e.Subject, e.Data)
	}
	if res.ID != id {
		return fmt.Errorf("reply on %s has id %d, want %d: %.200q", e.Subject, res.ID, id, e.Data)
	}
	if err := wantOK(res); err != nil {
		return fmt.Errorf("reply on %s: %w", e.Subject, err)
	}
	return nil
}

// g: one reply per request, ids preserved, pipelined requests, a request
// without a reply subject gets none.
func scenarioG(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	res, _, err := r.call(ctx, s, 7001, "ping", "", "_INBOX.t3g.1", 0)
	if err != nil {
		return err
	}
	if err := wantOK(res); err != nil {
		return err
	}
	// Three requests in one write, then one with no reply subject.
	var batch []byte
	ids := map[string]int64{"_INBOX.t3g.2": 7002, "_INBOX.t3g.3": 7003, "_INBOX.t3g.4": 7004}
	batch = append(batch, s.Request(r.cfg.node, "_INBOX.t3g.2", 7002, "ping", "")...)
	batch = append(batch, s.Request(r.cfg.node, "_INBOX.t3g.3", 7003, "terminal_info", "")...)
	batch = append(batch, s.Request(r.cfg.node, "_INBOX.t3g.4", 7004, "no_such_method", "")...)
	batch = append(batch, s.Request(r.cfg.node, "", 7005, "ping", "")...)
	if err := s.Write(batch, 0); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	for len(ids) > 0 {
		e, err := s.Until(sctx, fmt.Sprintf("replies on %d subjects", len(ids)), func(e natsfake.Event) bool {
			return e.Kind == natsfake.KindPub && e.Subject != natsfake.HelloSubject(r.cfg.node)
		})
		if err != nil {
			return err
		}
		want, ok := ids[e.Subject]
		if !ok {
			return fmt.Errorf("unexpected publish %s (second reply, or a reply to the request without a reply subject)", e)
		}
		delete(ids, e.Subject)
		var res natsfake.Response
		if err := json.Unmarshal(e.Data, &res); err != nil || res.Type != "res" || res.ID != want {
			return fmt.Errorf("reply on %s is not a response with id %d: %.200q", e.Subject, want, e.Data)
		}
		if e.Reply != "" {
			return fmt.Errorf("reply on %s carries a reply subject %q", e.Subject, e.Reply)
		}
		// no_such_method must fail, the others succeed.
		if res.OK == (want == 7004) {
			return fmt.Errorf("reply %d: ok=%v: %.200q", want, res.OK, e.Data)
		}
		// protocol.md: -7 is "unknown method"; any other code is a wrong reply.
		if want == 7004 && (res.Error == nil || res.Error.Code != -7) {
			return fmt.Errorf("reply %d: unknown method must fail with code -7 (E_UNSUPPORTED): %.200q", want, e.Data)
		}
	}
	// Two heartbeats with nothing else: no duplicate reply, nothing for 7005.
	if err := r.quiet(ctx, s, 2); err != nil {
		return err
	}
	r.notef("4 replies for 4 requests with reply subjects, ids 7001-7004 matched; none for 7005; 2 quiet heartbeats")
	return nil
}

// c: a server PING must be answered with PONG; a WebSocket ping with a pong
// carrying the same payload.
func scenarioC(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	for i := 1; i <= 3; i++ {
		t0 := time.Now()
		if err := s.Write([]byte("PING\r\n"), 0); err != nil {
			return fmt.Errorf("c/nats: %w", err)
		}
		sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
		_, err := s.Until(sctx, fmt.Sprintf("PONG for server PING %d", i), func(e natsfake.Event) bool { return e.Kind == natsfake.KindPong })
		cancel()
		if err != nil {
			return fmt.Errorf("c/nats: %w", err)
		}
		r.notef("c/nats: server PING %d answered in %s", i, time.Since(t0).Round(time.Millisecond))
	}
	if err := c.WriteRaw(natsfake.Frame(true, natsfake.OpPing, []byte("t3-c"))); err != nil {
		return fmt.Errorf("c/ws: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	e, err := s.Until(sctx, "WebSocket pong", func(e natsfake.Event) bool { return e.Kind == natsfake.KindWSPong })
	if err != nil {
		return fmt.Errorf("c/ws: %w", err)
	}
	if string(e.Data) != "t3-c" {
		return fmt.Errorf("c/ws: WebSocket pong payload %q, want %q", e.Data, "t3-c")
	}
	r.notef("c/ws: WebSocket ping answered with its payload")
	// checklog: the connection must have survived up to here (log-c).
	r.factTime("c_done", time.Now())
	return nil
}

// b: NATS messages fragmented over WebSocket continuation frames, with a
// control frame in between and frame boundaries that do not match NATS
// boundaries.
func scenarioB(ctx context.Context, r *runner) error {
	// b0: the 101 head and the INFO frame in one write, so the EA reads the
	// end of the handshake and the first frame together.
	r.srv.SetUpgradeExtra(natsfake.Frame(true, natsfake.OpBinary, natsfake.Info(1<<20, true)))
	c, err := r.accept(ctx, natsfake.TransportWS)
	r.srv.SetUpgradeExtra(nil)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshakeOpts(ctx, c, natsfake.Opts{InfoSent: true})
	if err != nil {
		return fmt.Errorf("b0: 101 head and INFO in one write: %w", err)
	}
	frag := func(msg []byte, cuts ...int) [][]byte {
		var fs [][]byte
		prev := 0
		for i, cut := range append(cuts, len(msg)) {
			op := natsfake.OpCont
			if i == 0 {
				op = natsfake.OpBinary
			}
			fs = append(fs, natsfake.Frame(cut == len(msg), op, msg[prev:cut]))
			prev = cut
		}
		return fs
	}
	// b1: one MSG in 4 fragments (cut after "MSG g", inside the JSON, between
	// the payload's CR and LF), an empty continuation and a ping in between,
	// all in one write.
	m1 := s.Request(r.cfg.node, "_INBOX.t3b.1", 7101, "ping", "")
	fs := frag(m1, 5, len(m1)-12, len(m1)-12, len(m1)-1)
	var one []byte
	for i, f := range fs {
		one = append(one, f...)
		if i == 1 {
			one = append(one, natsfake.Frame(true, natsfake.OpPing, []byte("t3-b"))...)
		}
	}
	if err := c.WriteRaw(one); err != nil {
		return fmt.Errorf("b1: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	var pong bool
	e, err := s.Until(sctx, "reply 7101 and the pong", func(e natsfake.Event) bool {
		if e.Kind == natsfake.KindWSPong && string(e.Data) == "t3-b" {
			pong = true
		}
		return e.Kind == natsfake.KindPub && e.Subject == "_INBOX.t3b.1"
	})
	if err != nil {
		return fmt.Errorf("b1: one MSG in 4 fragments with a ping between them: %w", err)
	}
	if err := replyFor(e, 7101); err != nil {
		return fmt.Errorf("b1: %w", err)
	}
	// b2: two MSGs cut into 3 fragments that straddle the message boundary,
	// each fragment in its own write.
	m2 := s.Request(r.cfg.node, "_INBOX.t3b.2", 7102, "ping", "")
	m3 := s.Request(r.cfg.node, "_INBOX.t3b.3", 7103, "ping", "")
	both := append(append([]byte{}, m2...), m3...)
	for _, f := range frag(both, len(m2)-3, len(m2)+7) {
		if err := c.WriteRaw(f); err != nil {
			return fmt.Errorf("b2: %w", err)
		}
		time.Sleep(r.cfg.gap) // fault shaping: one write per fragment; read boundaries not observed
	}
	wantID := map[string]int64{"_INBOX.t3b.2": 7102, "_INBOX.t3b.3": 7103}
	got := map[string]bool{}
	for len(got) < len(wantID) {
		e, err := s.Until(sctx, "replies 7102 and 7103", func(e natsfake.Event) bool {
			if e.Kind == natsfake.KindWSPong && string(e.Data) == "t3-b" {
				pong = true
			}
			return e.Kind == natsfake.KindPub && strings.HasPrefix(e.Subject, "_INBOX.t3b.")
		})
		if err != nil {
			return fmt.Errorf("b2: two MSGs in 3 fragments across the message boundary: %w", err)
		}
		id, known := wantID[e.Subject]
		if !known || got[e.Subject] {
			return fmt.Errorf("b2: unexpected or second reply on %s", e.Subject)
		}
		if err := replyFor(e, id); err != nil {
			return fmt.Errorf("b2: %w", err)
		}
		got[e.Subject] = true
	}
	if !pong {
		return fmt.Errorf("b1: no pong for the ping between fragments")
	}
	r.notef("101 head + INFO in one write accepted; 3 fragmented requests answered, ping between fragments answered")
	return nil
}

// a: every byte in its own write, with a pause above the EA's poll period
// after each, so that the byte boundaries of INFO, PONG and MSG most likely
// fall between two reads of the EA. Read boundaries are not observed: the
// network stack may coalesce writes, and the EA's parser accepts any split,
// so a run whose writes were coalesced passes too.
func scenarioA(ctx context.Context, r *runner) error {
	gap := r.cfg.gap
	// a/ws: the 101 head, then INFO, PONG and MSG frames, trickled byte by
	// byte. The head's gap is cut down to fit the EA's WS_HANDSHAKE_MS.
	hg := headGap(gap)
	r.srv.SetUpgradeTrickle(hg)
	c, err := r.accept(ctx, natsfake.TransportWS)
	r.srv.SetUpgradeTrickle(0)
	if err != nil {
		return fmt.Errorf("a/ws: %w", err)
	}
	r.notef("a/ws: 101 head (%d bytes) trickled at %s, %s in all", upgradeHeadLen, hg, time.Duration(upgradeHeadLen)*hg)
	s, err := r.handshake(ctx, c, 0, gap)
	if err != nil {
		c.Close()
		return fmt.Errorf("a/ws: %w", err)
	}
	res, _, err := r.call(ctx, s, 7201, "ping", "", "_INBOX.t3a.1", gap)
	if err == nil {
		err = wantOK(res)
	}
	if err != nil {
		c.Close()
		return fmt.Errorf("a/ws: frame bytes trickled: %w", err)
	}
	// Each NATS byte as its own WebSocket message, one per write.
	req := s.Request(r.cfg.node, "_INBOX.t3a.2", 7202, "ping", "")
	for i := range req {
		if err := c.WriteRaw(natsfake.Frame(true, natsfake.OpBinary, req[i:i+1])); err != nil {
			c.Close()
			return fmt.Errorf("a/ws: %w", err)
		}
		time.Sleep(gap) // fault shaping, not synchronisation
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	res, _, err = s.Reply(sctx, "_INBOX.t3a.2")
	if err == nil && res.ID != 7202 {
		err = fmt.Errorf("reply has id %d, want 7202", res.ID)
	}
	if err == nil {
		err = wantOK(res)
	}
	if err != nil {
		c.Close()
		return fmt.Errorf("a/ws: one frame per byte: %w", err)
	}
	c.Close()
	r.notef("a/ws: 101 head, INFO, PONG and request 7201 trickled; request 7202 one frame per byte")

	// a/tcp: refuse the upgrade so the EA uses TCP, then trickle the same.
	r.srv.SetWSMode(natsfake.WSRefuse400)
	c, err = r.accept(ctx, natsfake.TransportTCP)
	r.srv.SetWSMode(natsfake.WSAccept)
	if err != nil {
		return fmt.Errorf("a/tcp: %w", err)
	}
	defer c.Close()
	s, err = r.handshake(ctx, c, 0, gap)
	if err != nil {
		return fmt.Errorf("a/tcp: %w", err)
	}
	res, _, err = r.call(ctx, s, 7203, "ping", "", "_INBOX.t3a.3", gap)
	if err == nil {
		err = wantOK(res)
	}
	if err != nil {
		return fmt.Errorf("a/tcp: %w", err)
	}
	r.notef("a/tcp: INFO, PONG and request 7203 trickled")
	return nil
}

// e: the server ends the connection three ways; each time the EA must come
// back with a new session and announce it.
func scenarioE(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		c.Close()
		return err
	}
	prev := s.Hello.Session
	ends := []struct {
		name, fact string
		end        func(*natsfake.Session) error
	}{
		{"close (FIN)", "fin", func(s *natsfake.Session) error { s.C.Close(); return nil }},
		{"WebSocket close 1001", "1001", func(s *natsfake.Session) error {
			if err := s.C.WriteRaw(natsfake.CloseFrame(1001, "t3 going away")); err != nil {
				return err
			}
			// The EA must echo the close frame, then drop the connection.
			sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
			defer cancel()
			e, err := s.Until(sctx, "the EA's close frame", func(e natsfake.Event) bool { return e.Kind == natsfake.KindWSClose })
			if err != nil {
				return err
			}
			if e.Code != 1001 {
				return fmt.Errorf("close frame code %d, want the echoed 1001", e.Code)
			}
			s.C.Close()
			return nil
		}},
		{"reset (RST)", "rst", func(s *natsfake.Session) error { s.C.Reset(); return nil }},
		// What nats-server does on shutdown (seen in the e2e reconnect check,
		// 2026-12-11): a close frame, then the socket is closed without
		// waiting for the echo. The EA reads the frame, but its echo fails on
		// the closed socket; that failed send used to empty the receive buffer
		// the EA was still reading the close code from ("array out of range in
		// 'Ws.mqh'": the EA stopped and never reconnected).
		{"WebSocket close 1001, then FIN without waiting for the echo", "1001fin", func(s *natsfake.Session) error {
			if err := s.C.WriteRaw(natsfake.CloseFrame(1001, "t3 going away")); err != nil {
				return err
			}
			s.C.Close()
			return nil
		}},
	}
	// checklog (log-e) looks for exactly one disconnect line between each
	// end_<fact> and the following accept_<fact>.
	for _, end := range ends {
		t0 := time.Now()
		r.factTime("end_"+end.fact, t0)
		if err := end.end(s); err != nil {
			return fmt.Errorf("%s: %w", end.name, err)
		}
		c, err := r.accept(ctx, natsfake.TransportWS)
		if err != nil {
			return fmt.Errorf("after %s: %w", end.name, err)
		}
		r.factTime("accept_"+end.fact, c.Opened)
		s, err = r.handshake(ctx, c, 0, 0)
		if err != nil {
			c.Close()
			return fmt.Errorf("after %s: %w", end.name, err)
		}
		if s.Hello.Session == prev {
			c.Close()
			return fmt.Errorf("after %s: hello reuses session %s", end.name, prev)
		}
		r.notef("after %s: reconnected in %s, new session %s", end.name, c.Opened.Sub(t0).Round(time.Millisecond), s.Hello.Session)
		prev = s.Hello.Session
	}
	s.C.Close()
	return nil
}

// d: CONNECT rejected with -ERR 'Authorization Violation' three times (the
// first two leave the socket open, the third closes it at once, as
// nats-server does). Where the socket stays open the EA must drop it within
// `promptly` of the -ERR, not when its NATS_TIMEOUT_MS (5 s) runs out. It
// must wait InpReconnectMs between attempts, and no more than `promptly`
// beyond it, then succeed when the server accepts it again.
func scenarioD(ctx context.Context, r *runner) error {
	const rejects = 3
	var opened []time.Time
	for i := 1; i <= rejects; i++ {
		c, err := r.accept(ctx, "")
		if err != nil {
			return fmt.Errorf("attempt %d: %w", i, err)
		}
		opened = append(opened, c.Opened)
		s := &natsfake.Session{C: c}
		r.record(s)
		if err := s.Write(natsfake.Info(1<<20, true), 0); err != nil {
			c.Close()
			return err
		}
		sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
		e, err := s.Until(sctx, "CONNECT", func(e natsfake.Event) bool { return e.Kind == natsfake.KindConnect })
		if err != nil {
			cancel()
			c.Close()
			return fmt.Errorf("attempt %d: %w", i, err)
		}
		_ = e
		if err := s.Write([]byte("-ERR 'Authorization Violation'\r\n"), 0); err != nil {
			cancel()
			c.Close()
			return err
		}
		errAt := time.Now()
		if i == rejects {
			// The last time, close at once, as nats-server does after
			// an authorization error.
			cancel()
			c.Close()
			continue
		}
		// The EA must drop the connection itself and send nothing but its
		// CONNECT+PING: no SUB, no PUB.
		e, err = s.Until(sctx, "the EA to close after -ERR", func(e natsfake.Event) bool {
			return e.Kind == natsfake.KindSub || e.Kind == natsfake.KindPub
		})
		cancel()
		c.Close()
		switch {
		case err == nil:
			return fmt.Errorf("attempt %d: EA sent %s after -ERR 'Authorization Violation'", i, e)
		case e.Kind != natsfake.KindClosed:
			return fmt.Errorf("attempt %d: %w", i, err)
		}
		held := e.At.Sub(errAt)
		r.notef("attempt %d: EA closed the connection %s after -ERR", i, held.Round(time.Millisecond))
		if held > promptly {
			return fmt.Errorf("attempt %d: EA held the connection %s after -ERR 'Authorization Violation' (want <= %s): it did not treat the -ERR as fatal",
				i, held.Round(time.Millisecond), promptly)
		}
	}
	min, max := time.Duration(float64(r.cfg.reconnect)*0.75), r.cfg.reconnect+promptly
	for i := 1; i < len(opened); i++ {
		gap := opened[i].Sub(opened[i-1])
		r.notef("attempt %d -> %d: %s", i, i+1, gap.Round(time.Millisecond))
		if gap < min {
			return fmt.Errorf("attempt %d came %s after attempt %d, want >= %s (InpReconnectMs %s): tight reconnect loop",
				i+1, gap.Round(time.Millisecond), i, min, r.cfg.reconnect)
		}
		if gap > max {
			return fmt.Errorf("attempt %d came %s after attempt %d, want <= %s (InpReconnectMs %s + %s): not a plain backoff",
				i+1, gap.Round(time.Millisecond), i, max, r.cfg.reconnect, promptly)
		}
	}
	// The server lets it in again.
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("after the rejections: %w", err)
	}
	defer c.Close()
	gap := c.Opened.Sub(opened[len(opened)-1])
	r.notef("attempt %d -> %d: %s", rejects, rejects+1, gap.Round(time.Millisecond))
	if gap < min {
		return fmt.Errorf("attempt %d came %s after attempt %d: tight reconnect loop", rejects+1, gap.Round(time.Millisecond), rejects)
	}
	if gap > max {
		return fmt.Errorf("attempt %d came %s after attempt %d, want <= %s: not a plain backoff", rejects+1, gap.Round(time.Millisecond), rejects, max)
	}
	if _, err := r.handshake(ctx, c, 0, 0); err != nil {
		return fmt.Errorf("after the rejections: %w", err)
	}
	return nil
}

// f: the WebSocket upgrade is answered 400; the EA must fall back to the
// TCP port at once and say so in its hello.
func scenarioF(ctx context.Context, r *runner) error {
	for drained := false; !drained; {
		select {
		case <-r.srv.Refusals():
		default:
			drained = true
		}
	}
	r.srv.SetWSMode(natsfake.WSRefuse400)
	c, err := r.accept(ctx, natsfake.TransportTCP)
	r.srv.SetWSMode(natsfake.WSAccept)
	if err != nil {
		return err
	}
	defer c.Close()
	// The refusal is recorded right after the 400 goes out, before the EA
	// can have read it, so it is normally waiting already.
	var refused natsfake.Refusal
	rctx, rcancel := context.WithTimeout(ctx, r.cfg.step)
	defer rcancel()
	select {
	case refused = <-r.srv.Refusals():
	case <-rctx.Done():
		return fmt.Errorf("EA connected over TCP without trying the WebSocket port first")
	}
	if refused.Err != "" {
		return fmt.Errorf("the EA's opening handshake was invalid: %s", refused.Err)
	}
	fallback := c.Opened.Sub(refused.At)
	r.notef("upgrade refused at %s, TCP connection %s later", refused.At.Format("15:04:05.000"), fallback.Round(time.Millisecond))
	if fallback > r.cfg.reconnect/2 {
		return fmt.Errorf("TCP fallback took %s: it waited for a reconnect instead of falling back at once", fallback.Round(time.Millisecond))
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	res, _, err := r.call(ctx, s, 7301, "ping", "", "_INBOX.t3f.1", 0)
	if err != nil {
		return err
	}
	return wantOK(res)
}

// h: INFO announces a max_payload between the hello size and the size of a
// terminal_info response. The EA must answer that request with an error
// reply that fits, and never publish more than max_payload.
func scenarioH(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		c.Close()
		return err
	}
	res, ev, err := r.call(ctx, s, 7401, "terminal_info", "", "_INBOX.t3h.1", 0)
	c.Close()
	if err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	if err := wantOK(res); err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	full := ev.Size
	tiny := max(s.HelloSize, 256) + 64
	r.notef("hello %d bytes, terminal_info reply %d bytes: announcing max_payload %d", s.HelloSize, full, tiny)
	r.fact("max_payload", fmt.Sprint(tiny))
	r.fact("full_reply_bytes", fmt.Sprint(full))
	if full <= tiny {
		return fmt.Errorf("setup: terminal_info reply (%d bytes) is not larger than max_payload %d", full, tiny)
	}
	c, err = r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err = r.handshake(ctx, c, tiny, 0)
	if err != nil {
		return err
	}
	if s.Hello.Transport == "" {
		return fmt.Errorf("no hello")
	}
	res, ev, err = r.call(ctx, s, 7402, "terminal_info", "", "_INBOX.t3h.2", 0)
	if err != nil {
		return err
	}
	if res.OK || res.Error == nil || !strings.Contains(res.Error.Message, "max_payload") {
		return fmt.Errorf("reply 7402 (%d bytes) is not an error naming max_payload: %.200q", ev.Size, ev.Data)
	}
	r.notef("error reply %d bytes: %s", ev.Size, res.Error.Message)
	// Nothing else, in particular no oversized PUB (Until fails on one).
	if err := r.quiet(ctx, s, 2); err != nil {
		return err
	}
	// The connection is still usable.
	res, _, err = r.call(ctx, s, 7403, "ping", "", "_INBOX.t3h.3", 0)
	if err != nil {
		return fmt.Errorf("after the error reply: %w", err)
	}
	return wantOK(res)
}
