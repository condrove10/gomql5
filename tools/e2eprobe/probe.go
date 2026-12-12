package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// acceptor is what the probe needs from mt5.Server and natsbridge.Server.
type acceptor interface {
	Accept(ctx context.Context) (*mt5.Terminal, error)
	Close() error
}

// config holds every knob of one probe run. The zero values of the
// durations and sizes are not usable; main fills the defaults.
type config struct {
	Symbol    string
	Large     bool
	Reconnect bool
	Clients   bool // a second Go client on the same EA (its discover clears the subscriptions, then one shared set)
	Restart   bool // the Go side restarts while the EA keeps running (its discover clears the subscriptions)
	Node      bool // the EA's node id follows the login (SetLogin)

	AcceptWait time.Duration // first EA hello
	TickWait   time.Duration // first tick after a subscribe_ticks

	LargeCount    int           // bars asked for
	LargeMinBytes int           // the result must be at least this large
	LargeTimeout  time.Duration // one copy_rates_from_pos round trip
	LargeWait     time.Duration // until the terminal has LargeMinBytes of history
	LargeRetry    time.Duration // between attempts while the result is short
	// LargeRefused: the EA's MAX_FRAME (direct) or the server's max_payload
	// (nats) is below the response on purpose, so large passes only on the
	// EA's "response too large: " error within LargeTimeout.
	LargeRefused bool

	ReconnectWait time.Duration // old terminal closed, new session accepted
	QuietHellos   int           // new-session hellos that must pass without a tick

	// DiscoverWithin bounds the discover reply (clients, restart): the new
	// Server's Terminal must come within it of NewServer, which is started
	// right after a heartbeat hello. It must stay well under the EA's
	// heartbeat period (InpHeartbeatMs, 2000) so that only the reply to
	// gomql5.discover, not the next heartbeat, can be accepted in time.
	DiscoverWithin time.Duration

	// Disrupt drops the EA's NATS connection (scripts/e2e.sh: restart the
	// nats server). Required for Reconnect.
	Disrupt     func(ctx context.Context) error
	DisruptDesc string

	// Dial opens another Go-side NATS connection to the same server, as a
	// second application (Clients) or a restarted one (Restart) would.
	Dial func() (*nats.Conn, error)

	// SetLogin makes the EA see this account login ("0": logged out).
	// scripts/e2e.sh --check node writes it to the file that its build of the
	// EA with GOBRIDGE_E2E_LOGIN_FILE reads in place of ACCOUNT_LOGIN
	// (GoBridge.mq5 NodeLogin). Required for Node.
	SetLogin     func(ctx context.Context, login string) error
	SetLoginDesc string
	NodeLogins   []string      // set in turn; each must change the node id
	NodeWait     time.Duration // per login: bye, then the new node's Terminal
	ByeClose     time.Duration // the old Terminal must close this soon after its bye

	// Live (scripts/e2e.sh --account, live.go): the terminal has a broker
	// account. ExpectLogin (> 0) and ExpectServer are what account_info and
	// the hello must say; ExpectNode, when set (NATS), the node the EA must
	// end on. Everything must hold, and LiveFresh fresh ticks have arrived,
	// within LiveBudget of Start (goldrec's live classifier, MaxLag its L7).
	// What it records goes to LiveDir in goldrec's file format. The login is
	// masked in all output.
	Live         bool
	ExpectLogin  int64
	ExpectServer string
	ExpectNode   string
	Start        time.Time
	LiveBudget   time.Duration
	LiveFresh    int
	LivePoll     time.Duration
	MaxLag       time.Duration
	LiveDir      string
}

// probe runs the checks against one EA. nc is the Go side's NATS connection
// (nil for the direct transport); it is needed by the NATS checks only.
// Restart replaces acc and nc with the restarted Go side's; run closes the
// ones current at its end. bridge configures the Servers the checks create.
type probe struct {
	cfg    config
	acc    acceptor
	nc     *nats.Conn
	bridge natsbridge.Config
	out    io.Writer

	firstTick mt5.Tick // the tick tickAfterSubscribe saw last
}

// checkError names the check that failed.
type checkError struct {
	check string
	err   error
}

func (e *checkError) Error() string { return e.check + ": " + e.err.Error() }
func (e *checkError) Unwrap() error { return e.err }

func failf(check, format string, a ...any) error {
	return &checkError{check: check, err: fmt.Errorf(format, a...)}
}

func (p *probe) printf(format string, a ...any) {
	fmt.Fprintln(p.out, p.mask(fmt.Sprintf(format, a...)))
}

// logf prints a line in examples/basic's log format (date and time first),
// which scripts/e2e.sh parses for the hello lines.
func (p *probe) logf(format string, a ...any) {
	p.printf(time.Now().Format("2006/01/02 15:04:05 ")+format, a...)
}

// run: accept the EA, first tick, then the checks asked for. Every success
// prints one "<check>: ok ..." line; the last line is "probe: ok".
func (p *probe) run(ctx context.Context) error {
	if p.cfg.Reconnect && (p.nc == nil || p.cfg.Disrupt == nil) {
		return errors.New("probe: reconnect needs the nats transport and a disrupt command")
	}
	if (p.cfg.Clients || p.cfg.Restart) && (p.nc == nil || p.cfg.Dial == nil) {
		return errors.New("probe: clients and restart need the nats transport and Dial")
	}
	if p.cfg.Node && (p.nc == nil || p.cfg.SetLogin == nil || len(p.cfg.NodeLogins) == 0) {
		return errors.New("probe: node needs the nats transport, SetLogin and NodeLogins")
	}
	if p.cfg.Live && (p.cfg.ExpectLogin <= 0 || p.cfg.ExpectServer == "" || p.cfg.LiveDir == "" || p.cfg.LiveFresh < 1 || p.cfg.LivePoll <= 0 || p.cfg.MaxLag <= 0 || p.cfg.Node) {
		return errors.New("probe: live needs ExpectLogin, ExpectServer, LiveDir, LiveFresh, LivePoll and MaxLag, and not node")
	}
	defer func() {
		p.acc.Close()
		if p.nc != nil {
			p.nc.Close()
		}
	}()
	wait := p.cfg.AcceptWait
	if d := time.Until(p.liveDeadline()); p.cfg.Live && d < wait {
		wait = d // live: the EA's first hello is within the budget too
	}
	actx, cancel := context.WithTimeout(ctx, wait)
	term, err := p.acc.Accept(actx)
	cancel()
	if err != nil {
		return failf("accept", "no EA within %v: %w", wait.Round(time.Millisecond), err)
	}
	defer func() { term.Close() }() // the checks below may replace term
	p.printHello(term.Hello())
	if p.cfg.Live && p.cfg.ExpectNode != "" {
		if term, err = p.settleNode(ctx, term); err != nil {
			return err
		}
	}

	if err := p.tickAfterSubscribe(ctx, term, "tick", "tick"); err != nil {
		return err
	}
	if p.cfg.Live {
		if err := p.live(ctx, term, p.firstTick); err != nil {
			return err
		}
	}
	if p.cfg.Large {
		if err := p.large(ctx, term); err != nil {
			return err
		}
	}
	if p.cfg.Clients {
		if err := p.clients(ctx, term); err != nil {
			return err
		}
	}
	if p.cfg.Restart {
		if term, err = p.restart(ctx, term); err != nil {
			return err
		}
	}
	if p.cfg.Node {
		if term, err = p.node(ctx, term); err != nil {
			return err
		}
	}
	if p.cfg.Reconnect {
		if err := p.reconnect(ctx, term); err != nil {
			return err
		}
	}
	p.printf("probe: ok")
	return nil
}

func (p *probe) printHello(h protocol.Hello) {
	p.logf("EA %s connected: login=%d server=%q build=%d", h.EAVersion, h.Login, h.Server, h.Build)
	if h.Node != "" {
		p.logf("NATS node=%s session=%s transport=%s", h.Node, h.Session, h.Transport)
	}
}

// tickAfterSubscribe subscribes the symbol and waits for its first tick,
// printed after prefix ("tick" gives examples/basic's tick line).
func (p *probe) tickAfterSubscribe(ctx context.Context, term *mt5.Terminal, check, prefix string) error {
	sctx, cancel := context.WithTimeout(ctx, p.cfg.TickWait)
	defer cancel()
	if err := term.SubscribeTicks(sctx, p.cfg.Symbol); err != nil {
		return failf(check, "subscribe_ticks %s: %w", p.cfg.Symbol, err)
	}
	select {
	case tk, ok := <-term.Ticks():
		if !ok {
			return failf(check, "terminal closed before the first tick: %v", term.Err())
		}
		p.firstTick = tk
		p.printf("%s %s %s bid=%v ask=%v", prefix, tk.Symbol,
			mt5.ServerTimeMsc(tk.TimeMsc).Format("15:04:05.000"), tk.Bid, tk.Ask)
		return nil
	case <-sctx.Done():
		return failf(check, "no %s tick within %v of subscribe_ticks", p.cfg.Symbol, p.cfg.TickWait)
	}
}

// tooLarge prefixes the EA's E_FAIL message for a response over MAX_FRAME
// (direct) or max_payload (nats): docs/protocol.md.
const tooLarge = "response too large: "

// large asks for LargeCount M1 bars and needs a result of at least
// LargeMinBytes within LargeTimeout, decoded into strictly increasing bars,
// then a ping on the same terminal. While the EA answers with less (history
// still loading) it asks again until LargeWait. A request that times out is
// not retried: a response builder that grows quadratically shows up as one.
// With LargeRefused the EA's "response too large: " error is the pass (an EA
// that drops the response instead fails on the timeout) and a result of
// LargeMinBytes the failure.
func (p *probe) large(ctx context.Context, term *mt5.Terminal) error {
	const check = "large"
	params := map[string]any{"symbol": p.cfg.Symbol, "timeframe": int(mt5.TimeframeM1),
		"start": 0, "count": p.cfg.LargeCount}
	until := time.Now().Add(p.cfg.LargeWait)
	retry := time.NewTicker(p.cfg.LargeRetry)
	defer retry.Stop()
	for attempt := 1; ; attempt++ {
		var raw json.RawMessage
		cctx, cancel := context.WithTimeout(ctx, p.cfg.LargeTimeout)
		start := time.Now()
		err := term.Call(cctx, mt5.MethodCopyRatesFromPos, params, &raw)
		took := time.Since(start)
		cancel()
		var perr *protocol.Error
		switch {
		case err == nil && len(raw) >= p.cfg.LargeMinBytes && p.cfg.LargeRefused:
			return failf(check, "copy_rates_from_pos %s M1 count=%d: a %d byte result, want the EA's %q error (-large-refused)",
				p.cfg.Symbol, p.cfg.LargeCount, len(raw), tooLarge)
		case err == nil && len(raw) >= p.cfg.LargeMinBytes:
			var rates []mt5.Rate
			if err := json.Unmarshal(raw, &rates); err != nil {
				return failf(check, "%d bytes do not decode as rates: %v", len(raw), err)
			}
			for i := 1; i < len(rates); i++ {
				if rates[i].Time <= rates[i-1].Time {
					return failf(check, "bar %d time %d not after bar %d time %d", i, rates[i].Time, i-1, rates[i-1].Time)
				}
			}
			pctx, pcancel := context.WithTimeout(ctx, p.cfg.TickWait)
			_, perr := term.Ping(pctx)
			pcancel()
			if perr != nil {
				return failf(check, "ping after the large response: %w", perr)
			}
			p.printf("large: ok %s M1 count=%d: %d bars, %d bytes in %.2fs (attempt %d); ping ok",
				p.cfg.Symbol, p.cfg.LargeCount, len(rates), len(raw), took.Seconds(), attempt)
			return nil
		case err == nil:
			err = fmt.Errorf("result only %d bytes, want >= %d", len(raw), p.cfg.LargeMinBytes)
		case p.cfg.LargeRefused && errors.As(err, &perr) && perr.Code == protocol.ErrCodeFail && strings.HasPrefix(perr.Message, tooLarge):
			pctx, pcancel := context.WithTimeout(ctx, p.cfg.TickWait)
			_, pingErr := term.Ping(pctx)
			pcancel()
			if pingErr != nil {
				return failf(check, "ping after the refused response: %w", pingErr)
			}
			p.printf("large: ok refused %s M1 count=%d: %q in %.2fs (attempt %d); ping ok",
				p.cfg.Symbol, p.cfg.LargeCount, perr.Message, took.Seconds(), attempt)
			return nil
		case errors.As(err, &perr) && !strings.Contains(perr.Message, "too large"):
			// The EA answered (e.g. history not ready yet): ask again.
		default:
			return failf(check, "copy_rates_from_pos %s M1 count=%d after %.2fs: %w",
				p.cfg.Symbol, p.cfg.LargeCount, took.Seconds(), err)
		}
		if !time.Now().Before(until) {
			return failf(check, "after %d attempts in %v: %v", attempt, p.cfg.LargeWait, err)
		}
		p.printf("large: attempt %d: %v; asking again", attempt, err)
		select {
		case <-retry.C:
		case <-ctx.Done():
			return failf(check, "%v", ctx.Err())
		}
	}
}

// reconnect drops the EA's NATS connection (Disrupt) and checks the contract
// of docs/protocol.md "NATS transport": the old Terminal is closed with
// ErrClosed, the EA comes back as a new session of the same node, it sends no
// tick before Go subscribes again (it cleared its tick subscriptions:
// QuietHellos hellos of the new session pass without one), and ticks resume
// after subscribe_ticks on the new Terminal.
func (p *probe) reconnect(ctx context.Context, old *mt5.Terminal) error {
	const check = "reconnect"
	oh := old.Hello()
	// One channel for both subjects keeps the order they arrive in, so a
	// tick seen after the new session's first hello came from that session.
	msgs := make(chan *nats.Msg, 4096)
	helloSub, err := p.nc.ChanSubscribe(natsbridge.HelloWildcard, msgs)
	if err != nil {
		return failf(check, "subscribe %s: %w", natsbridge.HelloWildcard, err)
	}
	defer helloSub.Unsubscribe()
	tickSub, err := p.nc.ChanSubscribe(natsbridge.EventSubject(oh.Node, "tick"), msgs)
	if err != nil {
		return failf(check, "subscribe tick events: %w", err)
	}
	defer tickSub.Unsubscribe()
	if err := p.nc.Flush(); err != nil {
		return failf(check, "flush: %w", err)
	}

	wctx, cancel := context.WithTimeout(ctx, p.cfg.ReconnectWait)
	defer cancel()
	p.printf("reconnect: disrupt: %s", p.cfg.DisruptDesc)
	if err := p.cfg.Disrupt(wctx); err != nil {
		return failf(check, "disrupt (%s): %w", p.cfg.DisruptDesc, err)
	}
	p.printf("reconnect: disrupt done")

	select {
	case <-old.Done():
	case <-wctx.Done():
		return failf(check, "old terminal (session %s) still open %v after the disruption", oh.Session, p.cfg.ReconnectWait)
	}
	if !errors.Is(old.Err(), mt5.ErrClosed) {
		return failf(check, "old terminal ended with %v, want ErrClosed", old.Err())
	}
	term, err := p.acc.Accept(wctx)
	if err != nil {
		return failf(check, "no new session within %v: %w", p.cfg.ReconnectWait, err)
	}
	defer term.Close()
	nh := term.Hello()
	if nh.Node != oh.Node || nh.Session == oh.Session {
		return failf(check, "accepted node=%s session=%s, want node %s with a new session (old %s)", nh.Node, nh.Session, oh.Node, oh.Session)
	}

	// Quiet window: nobody has subscribed on the new session yet.
	hellos := 0
	for hellos < p.cfg.QuietHellos {
		select {
		case m := <-msgs:
			if !strings.HasPrefix(m.Subject, natsbridge.HelloSubject("")) {
				if hellos > 0 {
					return failf(check, "tick from session %s before Go subscribed (the EA kept its tick subscriptions across the reconnect): %s", nh.Session, m.Data)
				}
				continue // from the old session, before its connection dropped
			}
			var h protocol.Hello
			if json.Unmarshal(m.Data, &h) == nil && h.Node == nh.Node && h.Session == nh.Session {
				hellos++
			}
		case tk, ok := <-term.Ticks():
			if ok {
				return failf(check, "tick %s delivered on the new terminal before Go subscribed (the EA kept its tick subscriptions)", tk.Symbol)
			}
			return failf(check, "new terminal closed: %v", term.Err())
		case <-wctx.Done():
			return failf(check, "saw %d of %d hellos of session %s within %v", hellos, p.cfg.QuietHellos, nh.Session, p.cfg.ReconnectWait)
		}
	}
	if err := p.tickAfterSubscribe(ctx, term, check, "reconnect: tick"); err != nil {
		return err
	}
	p.printf("reconnect: ok node=%s session %s -> %s transport=%s; old terminal: %v; no tick in %d hellos before subscribe_ticks",
		nh.Node, oh.Session, nh.Session, nh.Transport, old.Err(), hellos)
	return nil
}

// quietHellos waits for QuietHellos hellos of the EA's (node, session) h,
// counted on nc, and returns the first tick a or b (nil: none) receives
// meanwhile, with the name of the Terminal that got it.
func (p *probe) quietHellos(ctx context.Context, check string, nc *nats.Conn, h protocol.Hello, a, b *mt5.Terminal, aName, bName string) (*mt5.Tick, string, error) {
	msgs := make(chan *nats.Msg, 256)
	sub, err := nc.ChanSubscribe(natsbridge.HelloWildcard, msgs)
	if err != nil {
		return nil, "", failf(check, "subscribe %s: %w", natsbridge.HelloWildcard, err)
	}
	defer sub.Unsubscribe()
	if err := nc.Flush(); err != nil {
		return nil, "", failf(check, "flush: %w", err)
	}
	wctx, cancel := context.WithTimeout(ctx, p.cfg.TickWait)
	defer cancel()
	var bt <-chan mt5.Tick // nil (never ready) without b
	if b != nil {
		bt = b.Ticks()
	}
	for hellos := 0; hellos < p.cfg.QuietHellos; {
		select {
		case m := <-msgs:
			var mh protocol.Hello
			if json.Unmarshal(m.Data, &mh) == nil && mh.Node == h.Node && mh.Session == h.Session {
				hellos++
			}
		case tk, ok := <-a.Ticks():
			if !ok {
				return nil, "", failf(check, "%s terminal closed: %v", aName, a.Err())
			}
			return &tk, aName, nil
		case tk, ok := <-bt:
			if !ok {
				return nil, "", failf(check, "%s terminal closed: %v", bName, b.Err())
			}
			return &tk, bName, nil
		case <-wctx.Done():
			return nil, "", failf(check, "saw %d of %d hellos of node %s session %s within %v", hellos, p.cfg.QuietHellos, h.Node, h.Session, p.cfg.TickWait)
		}
	}
	return nil, "", nil
}

// waitTick waits up to TickWait for a tick on term.
func (p *probe) waitTick(ctx context.Context, term *mt5.Terminal) (mt5.Tick, error) {
	wctx, cancel := context.WithTimeout(ctx, p.cfg.TickWait)
	defer cancel()
	select {
	case tk, ok := <-term.Ticks():
		if !ok {
			return mt5.Tick{}, fmt.Errorf("terminal closed: %v", term.Err())
		}
		return tk, nil
	case <-wctx.Done():
		return mt5.Tick{}, fmt.Errorf("no tick within %v", p.cfg.TickWait)
	}
}

// call runs one subscribe_ticks or unsubscribe_ticks within TickWait.
func (p *probe) call(ctx context.Context, check, who string, term *mt5.Terminal, subscribe bool, symbol string) error {
	cctx, cancel := context.WithTimeout(ctx, p.cfg.TickWait)
	defer cancel()
	var err error
	method := mt5.MethodSubscribeTicks
	if subscribe {
		err = term.SubscribeTicks(cctx, symbol)
	} else {
		method = mt5.MethodUnsubscribeTicks
		err = term.UnsubscribeTicks(cctx, symbol)
	}
	if err != nil {
		return failf(check, "%s %s(%q): %w", who, method, symbol, err)
	}
	return nil
}

// clients connects a second Go client (its own NATS connection and
// natsbridge.Server, as a second application would) to the EA the first
// client (a, subscribed to Symbol with its first tick received) uses, and
// pins down what docs/protocol.md "NATS transport" says about it: both get a
// Terminal for the same (node, session), the second one from the EA's reply
// to its discover (discoverAccept); tick subscriptions belong to the EA, one
// set for all clients, and one Go process controls them: the second client's
// discover clears the first one's (decision 2c); events reach every client.
// The EA sends a symbol's tick when it is new to the subscription or when the
// quote changes, so the check needs the unchanging quote of a terminal
// without an account (scripts/e2e.sh never logs in):
//
//  1. control, before the second client starts: a's repeated
//     subscribe_ticks brings no tick (a's subscription is live and the quote
//     has not moved);
//  2. after b's discover, b's subscribe_ticks brings a tick, to b and to a:
//     the discover dropped a's subscription, so the symbol is new again;
//  3. a's subscribe_ticks then brings none: the set is the EA's, shared;
//  4. b's unsubscribe_ticks("") and then a's subscribe_ticks bring a tick to
//     a: b removed the subscription a shares. The same tick reaches b.
func (p *probe) clients(ctx context.Context, a *mt5.Terminal) error {
	const check = "clients"
	ah := a.Hello()
	sym := p.cfg.Symbol
	nc, err := p.cfg.Dial()
	if err != nil {
		return failf(check, "second client: connect: %w", err)
	}
	defer nc.Close()

	if err := p.call(ctx, check, "first client", a, true, sym); err != nil {
		return err
	}
	tk, who, err := p.quietHellos(ctx, check, nc, ah, a, nil, "first client", "")
	if err != nil {
		return err
	}
	if tk != nil {
		return failf(check, "the first client's repeated subscribe_ticks %s brought a tick to the %s: the check needs an unchanging quote (a terminal without an account) and an EA that sends a tick only when it is new to the subscription", sym, who)
	}

	srv, b, took, err := p.discoverAccept(ctx, check, "second client", nc, ah)
	if srv != nil {
		defer srv.Close()
	}
	if err != nil {
		return err
	}
	defer b.Close()
	bh := b.Hello()
	if bh.Node != ah.Node || bh.Session != ah.Session {
		return failf(check, "second client got node=%s session=%s, want the first client's node %s session %s", bh.Node, bh.Session, ah.Node, ah.Session)
	}

	if err := p.call(ctx, check, "second client", b, true, sym); err != nil {
		return err
	}
	if _, err := p.waitTick(ctx, b); err != nil {
		return failf(check, "second client, subscribe_ticks %s after its discover: %v: the EA kept the first client's subscription across the second client's discover (decision 2c, docs/protocol.md: a discover clears the tick subscriptions)", sym, err)
	}
	if _, err := p.waitTick(ctx, a); err != nil {
		return failf(check, "first client: the tick the second client subscribed to: %v: events no longer reach every Go client of the node (docs/protocol.md)", err)
	}

	if err := p.call(ctx, check, "first client", a, true, sym); err != nil {
		return err
	}
	if tk, who, err = p.quietHellos(ctx, check, nc, ah, a, b, "first client", "second client"); err != nil {
		return err
	}
	if tk != nil {
		return failf(check, "the first client's subscribe_ticks %s after the second client's brought a tick to the %s: tick subscriptions are no longer one set per EA, shared by its Go clients (docs/protocol.md)", sym, who)
	}

	if err := p.call(ctx, check, "second client", b, false, ""); err != nil {
		return err
	}
	if err := p.call(ctx, check, "first client", a, true, sym); err != nil {
		return err
	}
	ta, err := p.waitTick(ctx, a)
	if err != nil {
		return failf(check, "first client, subscribe_ticks %s after the second client's unsubscribe_ticks(all): %v: the second client no longer removes the first one's subscription (docs/protocol.md: an empty unsubscribe_ticks clears the EA's set)", sym, err)
	}
	if _, err := p.waitTick(ctx, b); err != nil {
		return failf(check, "second client: the tick the first client subscribed to: %v: events no longer reach every Go client of the node (docs/protocol.md)", err)
	}
	p.printf("clients: ok second client on node=%s session=%s, found by discover in %v (bound %v); its discover cleared the first client's subscription (its subscribe_ticks %s gave a tick to both clients); the first client's subscribe_ticks then gave none in %d hellos (one set per EA); after the second client's unsubscribe_ticks(all) the first client's subscribe_ticks gave a new tick (%s), delivered to both clients",
		bh.Node, bh.Session, took.Round(time.Millisecond), p.cfg.DiscoverWithin, sym, p.cfg.QuietHellos, mt5.ServerTimeMsc(ta.TimeMsc).Format("15:04:05.000"))
	return nil
}

// discoverAccept starts a natsbridge.Server on nc and accepts the EA of
// hello h through its reply to gomql5.discover. A heartbeat hello would be
// accepted too, so it first waits on nc for one heartbeat hello of h's (node,
// session), then requires the Terminal within DiscoverWithin of NewServer
// (which publishes discover): the EA's next heartbeat is a whole
// InpHeartbeatMs away. Returns the Server whenever NewServer succeeded (the
// caller closes it), the Terminal and how long it took after NewServer.
func (p *probe) discoverAccept(ctx context.Context, check, who string, nc *nats.Conn, h protocol.Hello) (*natsbridge.Server, *mt5.Terminal, time.Duration, error) {
	msgs := make(chan *nats.Msg, 64)
	sub, err := nc.ChanSubscribe(natsbridge.HelloWildcard, msgs)
	if err != nil {
		return nil, nil, 0, failf(check, "%s: subscribe %s: %w", who, natsbridge.HelloWildcard, err)
	}
	defer sub.Unsubscribe()
	if err := nc.Flush(); err != nil {
		return nil, nil, 0, failf(check, "%s: flush: %w", who, err)
	}
	wctx, cancel := context.WithTimeout(ctx, p.cfg.ReconnectWait)
	defer cancel()
	for beat := false; !beat; {
		select {
		case m := <-msgs:
			var mh protocol.Hello
			beat = json.Unmarshal(m.Data, &mh) == nil && mh.Node == h.Node && mh.Session == h.Session
		case <-wctx.Done():
			return nil, nil, 0, failf(check, "%s: no heartbeat hello of node %s session %s within %v", who, h.Node, h.Session, p.cfg.ReconnectWait)
		}
	}
	start := time.Now()
	srv, err := natsbridge.NewServer(nc, p.bridge)
	if err != nil {
		return nil, nil, 0, failf(check, "%s: %w", who, err)
	}
	actx, cancel := context.WithTimeout(ctx, p.cfg.DiscoverWithin)
	defer cancel()
	term, err := srv.Accept(actx)
	if err != nil {
		return srv, nil, 0, failf(check, "%s: no terminal within %v of gomql5.discover (started right after a heartbeat hello of node %s session %s): the EA did not answer discover with its hello: %w", who, p.cfg.DiscoverWithin, h.Node, h.Session, err)
	}
	return srv, term, time.Since(start), nil
}

// restart replaces the Go side as a restarted process would: the first
// process goes away without unsubscribing anything (its natsbridge.Server and
// NATS connection close; Symbol was subscribed), a new connection and Server
// start. It pins down what docs/protocol.md "NATS transport" says: the
// running EA is found again as the same (node, session) by its reply to
// discover (discoverAccept), and that discover cleared the dead process's
// tick subscriptions (decision 2c): no tick arrives before the new process
// subscribes, even on a moving quote, and its subscribe_ticks brings a tick
// at once, even on the unchanging quote of a terminal without an account
// (the symbol is new to the EA's set again). A repeated subscribe_ticks then
// brings none. Returns the new Terminal (old on failure, for run to close).
func (p *probe) restart(ctx context.Context, old *mt5.Terminal) (*mt5.Terminal, error) {
	const check = "restart"
	oh := old.Hello()
	p.acc.Close()
	p.nc.Close()
	wctx, cancel := context.WithTimeout(ctx, p.cfg.ReconnectWait)
	defer cancel()
	select {
	case <-old.Done():
	case <-wctx.Done():
		return old, failf(check, "the first process's terminal still open after its Server closed")
	}
	nc, err := p.cfg.Dial()
	if err != nil {
		return old, failf(check, "restarted process: connect: %w", err)
	}
	srv, term, took, err := p.discoverAccept(ctx, check, "restarted process", nc, oh)
	if srv == nil {
		nc.Close()
		return old, err
	}
	p.acc, p.nc = srv, nc // run closes them
	if err != nil {
		return old, err
	}
	nh := term.Hello()
	if nh.Node != oh.Node || nh.Session != oh.Session {
		return term, failf(check, "restarted process got node=%s session=%s, want the running EA's node %s session %s", nh.Node, nh.Session, oh.Node, oh.Session)
	}
	sym := p.cfg.Symbol
	tk, _, err := p.quietHellos(ctx, check, nc, nh, term, nil, "new", "")
	if err != nil {
		return term, err
	}
	if tk != nil {
		return term, failf(check, "a %s tick reached the restarted process before it subscribed: the EA still streams the dead process's subscription after the discover (decision 2c, docs/protocol.md: a discover clears the tick subscriptions)", tk.Symbol)
	}
	if err := p.call(ctx, check, "new process", term, true, sym); err != nil {
		return term, err
	}
	first, err := p.waitTick(ctx, term)
	if err != nil {
		return term, failf(check, "the restarted process's subscribe_ticks %s: %v: the EA kept the dead process's subscription across the discover, so the symbol was not new to it (decision 2c, docs/protocol.md: a discover clears the tick subscriptions)", sym, err)
	}
	p.printf("restart: tick %s %s bid=%v ask=%v", first.Symbol,
		mt5.ServerTimeMsc(first.TimeMsc).Format("15:04:05.000"), first.Bid, first.Ask)
	if err := p.call(ctx, check, "new process", term, true, sym); err != nil {
		return term, err
	}
	again, _, err := p.quietHellos(ctx, check, nc, nh, term, nil, "new", "")
	if err != nil {
		return term, err
	}
	if again != nil {
		// The tick after the first subscribe proves the clear only when
		// subscribe_ticks does not re-send the tick on every call.
		return term, failf(check, "the restarted process's repeated subscribe_ticks %s brought a tick: subscribe_ticks re-sends the tick on every call, so the tick after the first one proves nothing", sym)
	}
	p.printf("restart: ok node=%s session %s found again by discover in %v (bound %v); the discover cleared the dead process's subscription (no tick in %d hellos before subscribing; subscribe_ticks %s gave a tick, a repeated one none in %d hellos)",
		nh.Node, nh.Session, took.Round(time.Millisecond), p.cfg.DiscoverWithin, p.cfg.QuietHellos, sym, p.cfg.QuietHellos)
	return term, nil
}

// nodeFor is the node id the EA derives from login (InpNode empty).
func nodeFor(login string) string {
	if strings.TrimLeft(login, "0") == "" {
		return "default"
	}
	return strings.TrimLeft(login, "0")
}

// node sets each of NodeLogins in turn (SetLogin) and checks, for every
// node id change (a login appears, the account switches, a logout), what
// GoBridge.mq5 does: the EA says bye for the old (node, session) before the
// new node announces itself; the old Terminal closes with ErrClosed within
// ByeClose of that bye (well before the heartbeat timeout); the new node
// comes through Accept with a new session and the same transport; it sends no
// tick for QuietHellos hellos (its tick subscriptions were cleared) and a
// tick once Go subscribes. Returns the last Terminal (cur on failure).
func (p *probe) node(ctx context.Context, cur *mt5.Terminal) (*mt5.Terminal, error) {
	for _, login := range p.cfg.NodeLogins {
		next, err := p.nodeChange(ctx, cur, login)
		if err != nil {
			return cur, err
		}
		cur = next
	}
	return cur, nil
}

func (p *probe) nodeChange(ctx context.Context, cur *mt5.Terminal, login string) (*mt5.Terminal, error) {
	const check = "node"
	oh := cur.Hello()
	want := nodeFor(login)
	if want == oh.Node {
		return nil, failf(check, "login %s keeps node %s: nothing would change", login, want)
	}
	// One channel keeps the order: the bye must come before the new node's
	// first hello. The new node's events are watched from the start: the EA
	// polls its subscriptions right after connecting, before natsbridge has
	// subscribed to the new node's events.
	msgs := make(chan *nats.Msg, 4096)
	evPrefix := natsbridge.EventSubject(want, "")
	for _, subj := range []string{natsbridge.ByeWildcard, natsbridge.HelloWildcard, evPrefix + ">"} {
		sub, err := p.nc.ChanSubscribe(subj, msgs)
		if err != nil {
			return nil, failf(check, "subscribe %s: %w", subj, err)
		}
		defer sub.Unsubscribe()
	}
	if err := p.nc.Flush(); err != nil {
		return nil, failf(check, "flush: %w", err)
	}
	wctx, cancel := context.WithTimeout(ctx, p.cfg.NodeWait)
	defer cancel()
	start := time.Now()
	if err := p.cfg.SetLogin(wctx, login); err != nil {
		return nil, failf(check, "set login %s (%s): %w", login, p.cfg.SetLoginDesc, err)
	}
	var byeAt time.Time
	for byeAt.IsZero() {
		select {
		case m := <-msgs:
			var v struct {
				Node    string `json:"node"`
				Session string `json:"session"`
			}
			if json.Unmarshal(m.Data, &v) != nil {
				continue
			}
			switch {
			case m.Subject == natsbridge.ByeSubject(oh.Node) && v.Node == oh.Node && v.Session == oh.Session:
				byeAt = time.Now()
			case strings.HasPrefix(m.Subject, natsbridge.HelloSubject("")) && v.Node != oh.Node:
				return nil, failf(check, "login %s: node %s announced (session %s) before the bye of node %s session %s", login, v.Node, v.Session, oh.Node, oh.Session)
			}
		case <-wctx.Done():
			return nil, failf(check, "login %s: no bye from node %s session %s within %v", login, oh.Node, oh.Session, p.cfg.NodeWait)
		}
	}
	select {
	case <-cur.Done():
	case <-time.After(p.cfg.ByeClose):
		return nil, failf(check, "login %s: terminal of node %s still open %v after its bye", login, oh.Node, p.cfg.ByeClose)
	}
	closedAfter := time.Since(byeAt)
	if !errors.Is(cur.Err(), mt5.ErrClosed) {
		return nil, failf(check, "login %s: terminal of node %s ended with %v, want ErrClosed", login, oh.Node, cur.Err())
	}
	term, err := p.acc.Accept(wctx)
	if err != nil {
		return nil, failf(check, "login %s: no terminal for node %s within %v: %w", login, want, p.cfg.NodeWait, err)
	}
	nh := term.Hello()
	if nh.Node != want || nh.Session == oh.Session || nh.Transport != oh.Transport {
		term.Close()
		return nil, failf(check, "login %s: accepted node=%s session=%s transport=%s, want node %s with a new session (old %s) over %s",
			login, nh.Node, nh.Session, nh.Transport, want, oh.Session, oh.Transport)
	}
	tk, _, err := p.quietHellos(ctx, check, p.nc, nh, term, nil, "new node's", "")
	early := ""
	for len(msgs) > 0 && err == nil && tk == nil && early == "" {
		if m := <-msgs; strings.HasPrefix(m.Subject, evPrefix) {
			early = m.Subject
		}
	}
	if err == nil && tk != nil {
		early = tk.Symbol + " tick"
	}
	if err == nil && early != "" {
		err = failf(check, "login %s: %s on node %s before Go subscribed: the EA kept its tick subscriptions across the node change", login, early, want)
	}
	if err == nil {
		err = p.tickAfterSubscribe(ctx, term, check, "node: tick")
	}
	if err != nil {
		term.Close()
		return nil, err
	}
	p.printf("node: ok login %s: node %s -> %s (session %s -> %s, transport %s); bye %.1fs after the change, old terminal closed %.2fs after the bye with %v; no tick in %d hellos before subscribe_ticks",
		login, oh.Node, nh.Node, oh.Session, nh.Session, nh.Transport, byeAt.Sub(start).Seconds(), closedAfter.Seconds(), cur.Err(), p.cfg.QuietHellos)
	return term, nil
}
