package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/condrove10/gomql5/tools/fakenats/natsfake"
)

// The EA's client PING schedule (Nats.mqh; TestEAConstants pins both).
const (
	eaPing        = 20 * time.Second // NATS_PING_MS
	eaMaxPingsOut = 3                // NATS_MAX_PINGS_OUT
)

// byeLate bounds how long after the runner script answered a reinit trigger
// a bye may still arrive (y3 waits this long for one that must not come).
// The script answers a second after the timeframe click; ByeOnFreshConnection
// is done 1.5 s after OnDeinit starts.
const byeLate = 5 * time.Second

// greet plays INFO, CONNECT, PING and (unless noPong) PONG on c.
func (r *runner) greet(ctx context.Context, c *natsfake.Conn, noPong bool) (*natsfake.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	s, err := natsfake.Greet(ctx, c, natsfake.Opts{User: r.cfg.user, Pass: r.cfg.pass, Node: r.cfg.node, NoPong: noPong, Beat: r.cfg.heartbeat})
	r.record(s)
	if err != nil {
		return s, fmt.Errorf("connection %d (%s): %w", c.ID, c.Transport, err)
	}
	return s, nil
}

// announce waits for the SUBs and the first hello after greet.
func (r *runner) announce(ctx context.Context, s *natsfake.Session) error {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	if err := s.Announce(ctx, r.cfg.node); err != nil {
		return fmt.Errorf("connection %d (%s): %w", s.C.ID, s.C.Transport, err)
	}
	r.notef("connection %d %s: hello session %s, %d bytes", s.C.ID, s.C.Transport, s.Hello.Session, s.HelloSize)
	r.addSession(s.Hello.Session, s.C.Transport)
	return nil
}

func (r *runner) byeName() string  { return "gomql5-ea-" + r.cfg.node + "-bye" }
func (r *runner) mainName() string { return "gomql5-ea-" + r.cfg.node }

// untilClosed reads until the connection ends and returns the publishes
// seen on the way.
func untilClosed(ctx context.Context, s *natsfake.Session, what string) ([]natsfake.Event, error) {
	var pubs []natsfake.Event
	for {
		e, err := s.Next(ctx)
		if errors.Is(err, natsfake.ErrClosed) {
			return pubs, nil
		}
		if err != nil {
			return pubs, fmt.Errorf("waiting for %s: %w", what, err)
		}
		if e.Kind == natsfake.KindPub {
			pubs = append(pubs, e)
		}
	}
}

// waitAck waits for the runner script's answer to a trigger.
func waitAck(ctx context.Context, acks <-chan ack) error {
	select {
	case a := <-acks:
		return a.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// byeConn serves a connection the EA opened only to say bye: greeting,
// then gomql5.bye.<node> for session and nothing else, then the close.
func (r *runner) byeConn(ctx context.Context, c *natsfake.Conn, session string) error {
	s, err := r.greet(ctx, c, false)
	if err != nil {
		return err
	}
	if s.Name() != r.byeName() {
		return fmt.Errorf("connection %d is not a bye connection: CONNECT name %q, want %q", c.ID, s.Name(), r.byeName())
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	e, err := natsfake.ByeConn(sctx, s, r.cfg.node)
	if err != nil {
		return fmt.Errorf("bye connection %d: %w", c.ID, err)
	}
	if _, err := natsfake.ParseBye(e.Data, r.cfg.node, session); err != nil {
		return fmt.Errorf("bye connection %d: %w", c.ID, err)
	}
	pubs, err := untilClosed(sctx, s, "the bye connection to close")
	if err != nil {
		return fmt.Errorf("bye connection %d: %w", c.ID, err)
	}
	if len(pubs) > 0 {
		return natsfake.Contractf("bye connection %d: published %s after the bye", c.ID, pubs[0])
	}
	r.notef("bye for session %s on new connection %d (%s), %s after it opened", session, c.ID, c.Transport, e.At.Sub(c.Opened).Round(time.Millisecond))
	return nil
}

// i: Go publishes {} on gomql5.discover; the EA must answer with its hello at
// once, not at its next heartbeat. Each discover is sent right after a
// heartbeat hello, so the next scheduled one is InpHeartbeatMs away, and the
// answer must come within a quarter of that. Then the discover must clear the
// tick subscriptions first (discoverClears).
func scenarioI(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	within := r.cfg.heartbeat / 4
	for k := 1; k <= 3; k++ {
		if err := r.quiet(ctx, s, 1); err != nil {
			return fmt.Errorf("discover %d: aligning on a heartbeat: %w", k, err)
		}
		t0 := time.Now()
		if err := s.Write(natsfake.Discover(s.DiscSid), 0); err != nil {
			return fmt.Errorf("discover %d: %w", k, err)
		}
		sctx, cancel := context.WithTimeout(ctx, within)
		e, err := s.Until(sctx, "a hello in reply to gomql5.discover", func(e natsfake.Event) bool { return e.Kind == natsfake.KindPub })
		cancel()
		if err != nil {
			return fmt.Errorf("discover %d: no hello within %s of gomql5.discover (the next heartbeat is %s away): %w", k, within, r.cfg.heartbeat, err)
		}
		if e.Subject != natsfake.HelloSubject(r.cfg.node) {
			return natsfake.Contractf("discover %d: unexpected publish %s", k, e)
		}
		var h natsfake.Hello
		if err := json.Unmarshal(e.Data, &h); err != nil {
			return natsfake.Contractf("discover %d: hello is not JSON: %v", k, err)
		}
		if err := natsfake.CheckHello(h, r.cfg.node, c.Transport, s.Beat); err != nil {
			return fmt.Errorf("discover %d: %w", k, err)
		}
		if h.Session != s.Hello.Session {
			return fmt.Errorf("discover %d: hello names session %s, the connection's is %s", k, h.Session, s.Hello.Session)
		}
		r.notef("discover %d: hello %s after gomql5.discover", k, e.At.Sub(t0).Round(time.Millisecond))
	}
	return r.discoverClears(ctx, s)
}

// discoverClears: a discover means a Go process started, and one Go process
// controls the tick subscriptions (docs/protocol.md, decision 2c), so the EA
// clears them before its hello. The symbol is subscribed (first tick), and a
// repeated subscribe_ticks must bring no tick until the next heartbeat: the
// control that the quote stands still (a terminal without an account) and
// that the EA sends a tick only for a symbol new to its subscriptions. After
// a discover, no tick may come until the next heartbeat (an EA that kept the
// subscription streams it on a moving quote, or re-sends it), and
// subscribe_ticks must bring a tick at once (on the still quote, an EA that
// kept it sends none). Last, in flight: a Go process subscribes right after
// Accept, so its subscribe_ticks can reach the EA right behind its discover,
// in one timer pass. Both go out in one write; the EA serves them in wire
// order (NatsTimer's Next loop), so the clear comes first and the
// subscription that follows must bring its tick. An EA that serves the
// request first loses it to the clear.
func (r *runner) discoverClears(ctx context.Context, s *natsfake.Session) error {
	sym := fmt.Sprintf(`,"symbol":%q`, r.cfg.symbol)
	evt := "gomql5." + r.cfg.node + ".evt.tick"
	isTick := func(e natsfake.Event) bool { return e.Kind == natsfake.KindPub && e.Subject == evt }
	subscribe := func(id int64) error {
		res, _, err := r.call(ctx, s, id, "subscribe_ticks", sym, fmt.Sprintf("_INBOX.t3i.%d", id-7600), 0)
		if err != nil {
			return fmt.Errorf("subscribe_ticks %s: %w", r.cfg.symbol, err)
		}
		return wantOK(res)
	}
	tick := func(what string) error {
		sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
		defer cancel()
		_, err := s.Until(sctx, what, isTick)
		return err
	}
	if err := subscribe(7601); err != nil {
		return err
	}
	if err := tick("the first tick event for " + r.cfg.symbol); err != nil {
		return fmt.Errorf("does the terminal have a quote for %s? %w", r.cfg.symbol, err)
	}
	if err := subscribe(7602); err != nil {
		return err
	}
	if err := r.quiet(ctx, s, 1); err != nil {
		return fmt.Errorf("control, after a repeated subscribe_ticks %s: %w (the scenario needs a quote that stands still, a terminal without an account, and an EA that sends a tick only for a symbol new to its subscriptions)", r.cfg.symbol, err)
	}
	t0 := time.Now()
	if err := s.Write(natsfake.Discover(s.DiscSid), 0); err != nil {
		return fmt.Errorf("subscriptions: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	e, err := s.Until(sctx, "a hello in reply to gomql5.discover", func(e natsfake.Event) bool { return e.Kind == natsfake.KindPub })
	cancel()
	if err != nil {
		return fmt.Errorf("subscriptions: %w", err)
	}
	if isTick(e) {
		return natsfake.Contractf("a %s tick right after gomql5.discover, before its hello: the EA streams a subscription made before the discover (it must clear them first, docs/protocol.md)", r.cfg.symbol)
	}
	if e.Subject != natsfake.HelloSubject(r.cfg.node) {
		return natsfake.Contractf("subscriptions: unexpected publish after gomql5.discover: %s", e)
	}
	if err := r.quiet(ctx, s, 1); err != nil {
		return fmt.Errorf("after gomql5.discover, before a new subscribe_ticks: %w (a tick here comes from a subscription made before the discover, which the EA must clear, docs/protocol.md)", err)
	}
	if err := subscribe(7603); err != nil {
		return err
	}
	if err := tick("a tick for the renewed subscription"); err != nil {
		return fmt.Errorf("subscribe_ticks %s after gomql5.discover brought no tick: the EA kept the subscription made before the discover, so the symbol was not new to it (docs/protocol.md: a discover clears the tick subscriptions): %w", r.cfg.symbol, err)
	}
	renewed := time.Since(t0)
	if err := r.inFlight(ctx, s, 7604, sym, isTick); err != nil {
		return err
	}
	res, _, err := r.call(ctx, s, 7605, "unsubscribe_ticks", "", "_INBOX.t3i.5", 0)
	if err != nil {
		return err
	}
	if err := wantOK(res); err != nil {
		return err
	}
	r.notef("discover cleared the tick subscriptions: no %s tick in one heartbeat after it, one %s after the renewed subscribe_ticks; a subscribe_ticks right behind a discover (one write) kept its tick", r.cfg.symbol, renewed.Round(time.Millisecond))
	return nil
}

// inFlight writes a discover and subscribe_ticks (request id) in one write,
// with the symbol subscribed, and requires the request's OK reply and a
// tick: the discover's clear must come first (see discoverClears).
func (r *runner) inFlight(ctx context.Context, s *natsfake.Session, id int64, sym string, isTick func(natsfake.Event) bool) error {
	inbox := fmt.Sprintf("_INBOX.t3i.%d", id-7600)
	b := append(natsfake.Discover(s.DiscSid), s.Request(r.cfg.node, inbox, id, "subscribe_ticks", sym)...)
	if err := s.Write(b, 0); err != nil {
		return fmt.Errorf("in-flight: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	replied, ticked := false, false
	for !replied || !ticked {
		e, err := s.Until(sctx, "the reply and a tick", func(e natsfake.Event) bool {
			return isTick(e) || (e.Kind == natsfake.KindPub && e.Subject == inbox)
		})
		if err != nil {
			if replied {
				return fmt.Errorf("in-flight: subscribe_ticks %s sent right behind gomql5.discover (one write) brought no tick: the EA served it before the discover's clear and lost it (it must serve them in wire order, docs/protocol.md): %w", r.cfg.symbol, err)
			}
			return fmt.Errorf("in-flight: subscribe_ticks %s sent right behind gomql5.discover (one write): %w", r.cfg.symbol, err)
		}
		if isTick(e) {
			ticked = true
			continue
		}
		var res natsfake.Response
		if err := json.Unmarshal(e.Data, &res); err != nil {
			return natsfake.Contractf("in-flight: reply on %s is not JSON: %v (%.200q)", inbox, err, e.Data)
		}
		if res.ID != id {
			return fmt.Errorf("in-flight: reply on %s has id %d, want %d", inbox, res.ID, id)
		}
		if err := wantOK(res); err != nil {
			return fmt.Errorf("in-flight: %w", err)
		}
		replied = true
	}
	return nil
}

// j: an event larger than max_payload must be dropped and logged, and the
// connection must stay up (nats-server would answer an oversized PUB with
// -ERR 'Maximum Payload Violation' and close it). The scenario measures the
// tick event at the full max_payload, then lowers max_payload with an INFO
// (a server may send INFO at any time) below the event but above the small
// replies, and subscribes again: the EA tries the event in the same timer
// pass that answers the subscription.
func scenarioJ(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	sym := fmt.Sprintf(`,"symbol":%q`, r.cfg.symbol)
	evt := "gomql5." + r.cfg.node + ".evt.tick"
	res, sub, err := r.call(ctx, s, 7501, "subscribe_ticks", sym, "_INBOX.t3j.1", 0)
	if err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	if err := wantOK(res); err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	e, err := s.Until(sctx, "the first tick event for "+r.cfg.symbol, func(e natsfake.Event) bool {
		return e.Kind == natsfake.KindPub && e.Subject == evt
	})
	if err != nil {
		return fmt.Errorf("measuring (does the terminal have a quote for %s?): %w", r.cfg.symbol, err)
	}
	full := e.Size
	res, unsub, err := r.call(ctx, s, 7502, "unsubscribe_ticks", sym, "_INBOX.t3j.2", 0)
	if err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	if err := wantOK(res); err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	res, ping, err := r.call(ctx, s, 7503, "ping", "", "_INBOX.t3j.3", 0)
	if err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	if err := wantOK(res); err != nil {
		return fmt.Errorf("measuring: %w", err)
	}
	small := max(sub.Size, unsub.Size, ping.Size) + 8
	tiny := small + (full-small)/2
	r.notef("tick event %d bytes, replies up to %d bytes: announcing max_payload %d", full, small-8, tiny)
	if tiny <= small || tiny >= full {
		return fmt.Errorf("setup: no max_payload between the replies (%d bytes) and the tick event (%d bytes)", small, full)
	}
	r.fact("evt_max_payload", fmt.Sprint(tiny))
	r.fact("evt_bytes", fmt.Sprint(full))
	if err := s.Write(natsfake.Info(tiny, true), 0); err != nil {
		return err
	}
	s.MaxPayload = tiny
	c.SetMaxPayload(tiny)
	tinyAt := time.Now()
	r.factTime("j_tiny", tinyAt)
	res, _, err = r.call(ctx, s, 7504, "subscribe_ticks", sym, "_INBOX.t3j.4", 0)
	if err != nil {
		return fmt.Errorf("under max_payload %d: %w", tiny, err)
	}
	if err := wantOK(res); err != nil {
		return err
	}
	// Anything the EA published before this reply has arrived before it.
	res, _, err = r.call(ctx, s, 7505, "ping", "", "_INBOX.t3j.5", 0)
	if err != nil {
		return fmt.Errorf("after the oversized event: %w", err)
	}
	if err := wantOK(res); err != nil {
		return err
	}
	for _, e := range s.Seen {
		if e.Kind == natsfake.KindPub && e.Subject == evt && e.At.After(tinyAt) && e.Size > tiny {
			return natsfake.Contractf("event published over max_payload %d: %s", tiny, e)
		}
	}
	// Back to the full max_payload: the heartbeat resumes on the same connection.
	if err := s.Write(natsfake.Info(1<<20, true), 0); err != nil {
		return err
	}
	s.MaxPayload = 1 << 20
	c.SetMaxPayload(1 << 20)
	if err := r.quiet(ctx, s, 1); err != nil {
		return fmt.Errorf("after max_payload went back up: %w", err)
	}
	if _, _, err := r.call(ctx, s, 7506, "unsubscribe_ticks", "", "_INBOX.t3j.6", 0); err != nil {
		return err
	}
	r.factTime("j_done", time.Now()) // checklog: no disconnect before this (the teardown follows)
	r.notef("no event published over max_payload %d; ping answered and heartbeat resumed on connection %d", tiny, c.ID)
	return nil
}

// k: the server goes silent without closing: it still reads, but sends
// nothing, not even PONG. The EA PINGs every NATS_PING_MS and must drop the
// connection once NATS_MAX_PINGS_OUT of them are unanswered, then reconnect
// with a new session.
func scenarioK(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		c.Close()
		return err
	}
	// The EA's PING clock starts at its CONNECT PING.
	var from time.Time
	for _, e := range s.Seen {
		if e.Kind == natsfake.KindPing {
			from = e.At
			break
		}
	}
	c.SetAutoPong(false)
	r.factTime("k_silent", time.Now())
	r.notef("server silent from now on (connection %d still read, nothing written)", c.ID)
	limit := time.Duration(eaMaxPingsOut+1)*r.cfg.ping + r.cfg.step
	kctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var pings []time.Time
	var closed time.Time
	for closed.IsZero() {
		e, err := s.Next(kctx)
		switch {
		case errors.Is(err, natsfake.ErrClosed):
			closed = e.At
			if closed.IsZero() {
				closed = time.Now()
			}
		case err != nil:
			c.Close()
			return fmt.Errorf("the EA kept the silent connection for %s (%d PINGs unanswered): %w", time.Since(from).Round(time.Second), len(pings), err)
		case e.Kind == natsfake.KindPing:
			pings = append(pings, e.At)
			r.notef("client PING %d at +%s", len(pings), e.At.Sub(from).Round(100*time.Millisecond))
		case e.Kind == natsfake.KindPub && e.Subject != natsfake.HelloSubject(r.cfg.node):
			c.Close()
			return natsfake.Contractf("unexpected publish %s", e)
		}
	}
	r.factTime("k_closed", closed)
	held := closed.Sub(from)
	r.notef("EA closed the connection +%s after its CONNECT PING, after %d unanswered PINGs", held.Round(100*time.Millisecond), len(pings))
	if len(pings) != eaMaxPingsOut {
		return fmt.Errorf("%d client PINGs before the EA dropped the connection, want %d (NATS_MAX_PINGS_OUT)", len(pings), eaMaxPingsOut)
	}
	prev := from
	for i, at := range append(pings, closed) {
		if g := at.Sub(prev); g < r.cfg.ping*3/4 || g > r.cfg.ping*5/4 {
			what := fmt.Sprintf("PING %d", i+1)
			if i == len(pings) {
				what = "the drop"
			}
			return fmt.Errorf("%s came %s after the previous step, want about NATS_PING_MS %s", what, g.Round(100*time.Millisecond), r.cfg.ping)
		}
		prev = at
	}
	c2, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("after the stale drop: %w", err)
	}
	defer c2.Close()
	s2, err := r.handshake(ctx, c2, 0, 0)
	if err != nil {
		return fmt.Errorf("after the stale drop: %w", err)
	}
	if s2.Hello.Session == s.Hello.Session {
		return fmt.Errorf("after the stale drop: hello reuses session %s", s.Hello.Session)
	}
	r.notef("reconnected %s after the drop, new session %s", c2.Opened.Sub(closed).Round(time.Millisecond), s2.Hello.Session)
	return nil
}

// y: OnDeinit says bye. The runner script re-initialises the EA by switching
// its chart's timeframe (OnDeinit, then OnInit, with the EA's sockets intact).
//
//	y1  the session is live: the bye goes out on its own connection, is
//	    flushed (PING answered), and no second bye follows.
//	y2  the session's connection dies right after the bye (the server resets
//	    it and does not answer the flush): the EA must say bye again on a new
//	    connection (ByeOnFreshConnection).
//	y3  the session was lost and the EA is still connecting (CONNECT sent,
//	    PONG withheld): that session was never announced, so no bye at all.
func scenarioY(ctx context.Context, r *runner) error {
	node := r.cfg.node
	wctx, cancel := context.WithTimeout(ctx, r.cfg.triggerWait)
	defer cancel()
	isPub := func(e natsfake.Event) bool {
		return e.Kind == natsfake.KindPub && e.Subject != natsfake.HelloSubject(node)
	}

	// y1
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("y1: %w", err)
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return fmt.Errorf("y1: %w", err)
	}
	s1 := s.Hello.Session
	r.fact("y1_session", s1)
	r.factTime("y1_trigger", time.Now())
	acks := r.trigger(ctx, "reinit")
	e, err := s.Until(wctx, "the bye on the session's own connection", isPub)
	if err != nil {
		return fmt.Errorf("y1: %w%s", err, r.byeElsewhere(ctx, s1))
	}
	if e.Subject != natsfake.ByeSubject(node) {
		return natsfake.Contractf("y1: unexpected publish %s", e)
	}
	if _, err := natsfake.ParseBye(e.Data, node, s1); err != nil {
		return fmt.Errorf("y1: %w", err)
	}
	pubs, err := untilClosed(wctx, s, "the EA to close after the bye")
	if err != nil {
		return fmt.Errorf("y1: %w", err)
	}
	if len(pubs) > 0 {
		return natsfake.Contractf("y1: published %s after the bye", pubs[0])
	}
	flushed := false
	for _, x := range s.Seen {
		flushed = flushed || (x.Kind == natsfake.KindPing && x.At.After(e.At.Add(-time.Millisecond)))
	}
	if !flushed {
		return fmt.Errorf("y1: no PING after the bye: the EA closed without flushing it")
	}
	if err := waitAck(wctx, acks); err != nil {
		return fmt.Errorf("y1: %w", err)
	}
	r.notef("y1: bye for session %s on its own connection %d, flushed, then closed", s1, c.ID)
	// The re-initialised EA: a normal connection, not a second bye.
	c, err = r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("y1: after the re-init: %w", err)
	}
	s, err = r.greet(ctx, c, false)
	if err != nil {
		return fmt.Errorf("y1: after the re-init: %w", err)
	}
	if s.Name() != r.mainName() {
		return fmt.Errorf("y1: after the flushed bye the next connection is %q, want the re-initialised EA's %q (a second bye?)", s.Name(), r.mainName())
	}
	if err := r.announce(ctx, s); err != nil {
		return fmt.Errorf("y1: after the re-init: %w", err)
	}
	if s.Hello.Session == s1 {
		return fmt.Errorf("y1: the re-initialised EA reuses session %s", s1)
	}

	// y2
	s2 := s.Hello.Session
	r.fact("y2_session", s2)
	c.SetAutoPong(false)
	r.factTime("y2_trigger", time.Now())
	acks = r.trigger(ctx, "reinit")
	e, err = s.Until(wctx, "the bye on the session's own connection", isPub)
	if err != nil {
		return fmt.Errorf("y2: %w", err)
	}
	c.Reset() // the socket dies right after the bye; the flush gets no PONG
	if e.Subject != natsfake.ByeSubject(node) {
		return natsfake.Contractf("y2: unexpected publish %s", e)
	}
	if _, err := natsfake.ParseBye(e.Data, node, s2); err != nil {
		return fmt.Errorf("y2: %w", err)
	}
	bc, err := r.accept(ctx, "")
	if err != nil {
		return fmt.Errorf("y2: no new connection for the bye after the session's connection died: %w", err)
	}
	if err := r.byeConn(ctx, bc, s2); err != nil {
		return fmt.Errorf("y2: %w", err)
	}
	if err := waitAck(wctx, acks); err != nil {
		return fmt.Errorf("y2: %w", err)
	}
	c, err = r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("y2: after the re-init: %w", err)
	}
	s, err = r.greet(ctx, c, false)
	if err != nil {
		return fmt.Errorf("y2: after the re-init: %w", err)
	}
	if s.Name() != r.mainName() {
		return fmt.Errorf("y2: a second bye connection (%q) after the bye was confirmed", s.Name())
	}
	if err := r.announce(ctx, s); err != nil {
		return fmt.Errorf("y2: after the re-init: %w", err)
	}

	// y3
	s3 := s.Hello.Session
	c.Close() // s3 is lost; the EA reconnects after InpReconnectMs
	c, err = r.accept(ctx, "")
	if err != nil {
		return fmt.Errorf("y3: %w", err)
	}
	hs, err := r.greet(ctx, c, true)
	if err != nil {
		return fmt.Errorf("y3: %w", err)
	}
	if hs.Name() != r.mainName() {
		return fmt.Errorf("y3: after losing session %s the EA opened %q, want %q", s3, hs.Name(), r.mainName())
	}
	r.factTime("y3_trigger", time.Now())
	acks = r.trigger(ctx, "reinit")
	held := []*natsfake.Conn{c}
	var window <-chan time.Time
	for done := false; !done; {
		select {
		case a := <-acks:
			if a.Err != nil {
				return fmt.Errorf("y3: %w", a.Err)
			}
			window = time.After(byeLate)
		case <-window:
			done = true
		case nc := <-r.srv.Conns():
			r.track(nc)
			hs, err := r.greet(ctx, nc, true)
			if err != nil {
				r.notef("y3: held connection %d: %v", nc.ID, err)
				continue
			}
			if hs.Name() == r.byeName() {
				detail := ""
				if e, err := natsfake.ByeConn(wctx, hs, r.cfg.node); err == nil {
					detail = fmt.Sprintf(": %s", e.Data)
				}
				return fmt.Errorf("y3: bye connection %d although no session was announced since %s was lost%s", nc.ID, s3, detail)
			}
			held = append(held, nc)
		case <-wctx.Done():
			return fmt.Errorf("y3: %w", wctx.Err())
		}
	}
	r.notef("y3: %d connections held before READY across the re-init; no bye connection within %s of the answer", len(held), byeLate)
	for _, hc := range held {
		hc.Close()
	}
	r.factTime("y3_end", time.Now())
	// The EA comes back.
	c, err = r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return fmt.Errorf("y3: after the re-init: %w", err)
	}
	if _, err := r.handshake(ctx, c, 0, 0); err != nil {
		return fmt.Errorf("y3: after the re-init: %w", err)
	}
	return nil
}

// byeElsewhere looks for a bye on a new connection, to explain a y1
// failure. It waits at most a step.
func (r *runner) byeElsewhere(ctx context.Context, session string) string {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.step)
	defer cancel()
	c, err := r.srv.Next(ctx)
	if err != nil {
		return ""
	}
	r.track(c)
	if err := r.byeConn(ctx, c, session); err != nil {
		return fmt.Sprintf(" (next connection %d: %v)", c.ID, err)
	}
	return fmt.Sprintf(" (the bye came on new connection %d instead)", c.ID)
}

// z: the terminal shuts down (docker stop closes its main window). The bye
// must reach the server: on the session's connection, or on a new one when
// the terminal has already invalidated that socket. Always the last scenario.
func scenarioZ(ctx context.Context, r *runner) error {
	c, err := r.accept(ctx, natsfake.TransportWS)
	if err != nil {
		return err
	}
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	sz := s.Hello.Session
	r.fact("z_session", sz)
	r.factTime("z_trigger", time.Now())
	acks := r.trigger(ctx, "stop")
	wctx, cancel := context.WithTimeout(ctx, r.cfg.triggerWait)
	defer cancel()
	e, err := s.Until(wctx, "the bye", func(e natsfake.Event) bool {
		return e.Kind == natsfake.KindPub && e.Subject != natsfake.HelloSubject(r.cfg.node)
	})
	path := "own"
	switch {
	case err == nil:
		if e.Subject != natsfake.ByeSubject(r.cfg.node) {
			return natsfake.Contractf("unexpected publish %s", e)
		}
		if _, err := natsfake.ParseBye(e.Data, r.cfg.node, sz); err != nil {
			return err
		}
		r.notef("bye for session %s on its own connection %d", sz, c.ID)
	case errors.Is(err, natsfake.ErrClosed):
		path = "new"
		r.notef("the session's connection %d closed without a bye (%v); waiting for a bye connection", c.ID, err)
		bc, err := r.accept(ctx, "")
		if err != nil {
			return fmt.Errorf("no bye: the session's connection closed and no new connection came: %w", err)
		}
		if err := r.byeConn(ctx, bc, sz); err != nil {
			return err
		}
	default:
		return err
	}
	r.fact("z_path", path)
	if err := waitAck(wctx, acks); err != nil {
		return err
	}
	return nil
}

// w: InpNatsWsPort=0 (NATS_WS_PORT=0): every connection is nats-tcp and the
// WebSocket port is never dialled, not even once to fail.
func scenarioW(ctx context.Context, r *runner) error {
	for i := 1; i <= 2; i++ {
		c, err := r.accept(ctx, natsfake.TransportTCP)
		if err != nil {
			return fmt.Errorf("connection %d: %w", i, err)
		}
		s, err := r.handshake(ctx, c, 0, 0)
		if err != nil {
			c.Close()
			return err
		}
		res, _, err := r.call(ctx, s, int64(7600+i), "ping", "", fmt.Sprintf("_INBOX.t3w.%d", i), 0)
		c.Close() // the next connection is a reconnect
		if err != nil {
			return err
		}
		if err := wantOK(res); err != nil {
			return err
		}
	}
	if n := r.srv.WSDials(); n > 0 {
		return fmt.Errorf("the WebSocket port was dialled %d times although InpNatsWsPort=0", n)
	}
	r.notef("setup and 2 connections over nats-tcp; the WebSocket port was never dialled")
	return nil
}

// n: empty InpNode and no account login: the node is "default" (rpc subject
// gomql5.default.rpc), and it stays put: no reconnect over several
// heartbeats while the login stays 0.
func scenarioN(ctx context.Context, r *runner) error {
	if r.cfg.node != "default" {
		return fmt.Errorf("n expects -node default (got %q): run the terminal without GOBRIDGE_NODE", r.cfg.node)
	}
	c, err := r.accept(ctx, "")
	if err != nil {
		return err
	}
	defer c.Close()
	s, err := r.handshake(ctx, c, 0, 0)
	if err != nil {
		return err
	}
	if s.Hello.Login != 0 {
		return fmt.Errorf("the terminal is logged in (hello login %d): n checks the node without a login", s.Hello.Login)
	}
	res, _, err := r.call(ctx, s, 7701, "ping", "", "_INBOX.t3n.1", 0)
	if err != nil {
		return err
	}
	if err := wantOK(res); err != nil {
		return err
	}
	if err := r.quiet(ctx, s, 4); err != nil {
		return fmt.Errorf("node 'default' did not stay put: %w", err)
	}
	r.notef("node 'default' (login 0), rpc on %s answered, 4 heartbeats on connection %d", natsfake.RPCSubject("default"), c.ID)
	return nil
}

// v: InpNode is not a single subject token ('a.b', '*', '>', 'a b') or is
// reserved ('hello', 'bye'; docs/protocol.md "Node"), or (-v-heartbeat-ms)
// InpHeartbeatMs is outside [100, 600000]: OnInit refuses it, so the EA never
// connects. The log check (log-v) requires the refusal line, which also shows
// that the EA did start.
func scenarioV(ctx context.Context, r *runner) error {
	if r.cfg.vHeartbeat != 0 {
		r.fact("heartbeat_ms", strconv.Itoa(r.cfg.vHeartbeat))
	} else {
		r.fact("node", r.cfg.node)
	}
	vctx, cancel := context.WithTimeout(ctx, r.cfg.noneFor)
	defer cancel()
	bad := fmt.Sprintf("InpNode %q is invalid or reserved", r.cfg.node)
	if r.cfg.vHeartbeat != 0 {
		bad = fmt.Sprintf("InpHeartbeatMs %d is outside [%d, %d]", r.cfg.vHeartbeat, eaHeartbeatMin, eaHeartbeatMax)
	}
	select {
	case c := <-r.srv.Conns():
		r.track(c)
		var subs []string
		if s, err := r.greet(ctx, c, false); err == nil {
			sctx, cancel := context.WithTimeout(ctx, r.cfg.step)
			for len(subs) < 2 {
				e, err := s.Until(sctx, "SUBs", func(e natsfake.Event) bool { return e.Kind == natsfake.KindSub })
				if err != nil {
					break
				}
				subs = append(subs, e.Subject)
			}
			cancel()
		}
		return fmt.Errorf("the EA connected (%s, SUBs %s) although %s",
			c.Transport, strings.Join(subs, " "), bad)
	case <-vctx.Done():
	}
	if n := r.srv.WSDials(); n > 0 {
		return fmt.Errorf("the WebSocket port was dialled %d times although %s", n, bad)
	}
	r.notef("no connection in %s", r.cfg.noneFor)
	return nil
}
