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

	AcceptWait time.Duration // first EA hello
	TickWait   time.Duration // first tick after a subscribe_ticks

	LargeCount    int           // bars asked for
	LargeMinBytes int           // the result must be at least this large
	LargeTimeout  time.Duration // one copy_rates_from_pos round trip
	LargeWait     time.Duration // until the terminal has LargeMinBytes of history
	LargeRetry    time.Duration // between attempts while the result is short

	ReconnectWait time.Duration // old terminal closed, new session accepted
	QuietHellos   int           // new-session hellos that must pass without a tick

	// Disrupt drops the EA's NATS connection (scripts/e2e.sh: restart the
	// nats server). Required for Reconnect.
	Disrupt     func(ctx context.Context) error
	DisruptDesc string
}

// probe runs the checks against one EA. nc is the Go side's NATS connection
// (nil for the direct transport); it is needed by Reconnect only.
type probe struct {
	cfg config
	acc acceptor
	nc  *nats.Conn
	out io.Writer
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
	fmt.Fprintf(p.out, format+"\n", a...)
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
	actx, cancel := context.WithTimeout(ctx, p.cfg.AcceptWait)
	term, err := p.acc.Accept(actx)
	cancel()
	if err != nil {
		return failf("accept", "no EA within %v: %w", p.cfg.AcceptWait, err)
	}
	defer term.Close()
	p.printHello(term.Hello())

	if err := p.tickAfterSubscribe(ctx, term, "tick", "tick"); err != nil {
		return err
	}
	if p.cfg.Large {
		if err := p.large(ctx, term); err != nil {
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
		p.printf("%s %s %s bid=%v ask=%v", prefix, tk.Symbol,
			mt5.ServerTimeMsc(tk.TimeMsc).Format("15:04:05.000"), tk.Bid, tk.Ask)
		return nil
	case <-sctx.Done():
		return failf(check, "no %s tick within %v of subscribe_ticks", p.cfg.Symbol, p.cfg.TickWait)
	}
}

// large asks for LargeCount M1 bars and needs a result of at least
// LargeMinBytes within LargeTimeout, decoded into strictly increasing bars,
// then a ping on the same terminal. While the EA answers with less (history
// still loading) it asks again until LargeWait. A request that times out is
// not retried: a response builder that grows quadratically shows up as one.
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
	helloSub, err := p.nc.ChanSubscribe(natsbridge.SubjectHello, msgs)
	if err != nil {
		return failf(check, "subscribe %s: %w", natsbridge.SubjectHello, err)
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
			if m.Subject != natsbridge.SubjectHello {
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
