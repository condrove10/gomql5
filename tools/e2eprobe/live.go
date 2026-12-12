package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/apps/goldrec/record"
	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
	"github.com/condrove10/gomql5/protocol"
)

// The live check (scripts/e2e.sh --account): the terminal runs with a broker
// account. It passes when, within LiveBudget of the probe's start,
//
//   - (with ExpectNode) the EA's node is ExpectNode. While the terminal logs
//     in the EA may first announce node "default"; that Terminal must end
//     (bye) and the next one come with ExpectNode. Any other node fails;
//   - goldrec's live classifier (record.CheckLive, the rules behind
//     goldrec -check-live, L1 L2 L4 L5 L6 L7) says ok for what the probe
//     recorded in goldrec's file format in LiveDir: account_info names
//     ExpectLogin on ExpectServer, terminal_info says the trade server is
//     connected, and LiveFresh fresh ticks (not the cached quote the EA sends
//     first) followed, recent on the broker's clock and not lagging;
//   - (NATS) the EA's latest hello names ExpectLogin and ExpectServer.
//
// A definite verdict (wrong_account, fallback_server, stale_ticks, lagging)
// fails at once; what is merely missing fails at the budget. The login is
// never printed: every output line has it replaced by "<login>".

// liveLog writes the live check's observations as goldrec writes them
// (events.jsonl, prices.jsonl; one run, connection 1), so that record.CheckLive
// judges them exactly as it judges the recorder's.
type liveLog struct {
	dir    string
	run    string
	ev, pr *os.File
	seq    uint64

	login      int64
	server     string
	company    string
	connected  bool
	serverTime int64

	acct *[3]string // the last account event written: login, server, company
	conn *bool      // the last terminal_info event written
}

func newLiveLog(dir string) (*liveLog, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &liveLog{dir: dir, run: "e2eprobe-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	var err error
	if l.ev, err = os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		return nil, err
	}
	if l.pr, err = os.OpenFile(filepath.Join(dir, "prices.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err != nil {
		l.ev.Close()
		return nil, err
	}
	// A reused directory: CheckLive judges the latest run only.
	if err := l.event(map[string]any{"kind": "run_start"}); err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

func (l *liveLog) close() {
	l.ev.Close()
	l.pr.Close()
}

func writeLine(f *os.File, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n')) // one write: CheckLive reads finished lines only
	return err
}

func (l *liveLog) event(kv map[string]any) error {
	kv["run_id"] = l.run
	kv["conn"] = 1
	kv["at"] = time.Now().UTC()
	return writeLine(l.ev, kv)
}

// price appends one tick, with the account and connection state of the latest
// health poll (as the recorder does).
func (l *liveLog) price(sym string, tk mt5.Tick) error {
	at := tk.ReceivedAt
	if at.IsZero() {
		at = time.Now()
	}
	l.seq++
	return writeLine(l.pr, record.PriceRecord{Schema: record.Schema, ID: fmt.Sprintf("%s-%d", l.run, l.seq),
		RunID: l.run, Conn: 1, Seq: l.seq, Feed: "mt5", Company: l.company, Server: l.server, Login: l.login,
		BrokerSymbol: sym, Instrument: sym, TradeServerConnected: l.connected, Bid: tk.Bid, Ask: tk.Ask,
		Last: tk.Last, Volume: tk.Volume, VolumeReal: tk.VolumeReal, Flags: int(tk.Flags),
		ProviderTimeMsc: tk.TimeMsc, ProviderTimeText: mt5.ServerTimeMsc(tk.TimeMsc).Format("2006-01-02T15:04:05.000"),
		ProviderTimeBasis: "broker_trade_server_wallclock", ReceivedAt: at.UTC(), ServerTime: l.serverTime})
}

// poll is the recorder's health poll: account_info, terminal_info, ping. A
// failed call keeps the previous value and writes nothing. Events go out on
// change, before the state they announce.
func (l *liveLog) poll(ctx context.Context, term *mt5.Terminal, timeout time.Duration) error {
	actx, cancel := context.WithTimeout(ctx, timeout)
	a, err := term.AccountInfo(actx)
	cancel()
	if err == nil {
		now := [3]string{strconv.FormatInt(a.Login, 10), a.Server, a.Company}
		if l.acct == nil || *l.acct != now {
			if err := l.event(map[string]any{"kind": "account", "login": a.Login, "server": a.Server, "company": a.Company}); err != nil {
				return err
			}
			l.acct = &now
		}
		l.login, l.server, l.company = a.Login, a.Server, a.Company
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	ti, err := term.TerminalInfo(tctx)
	cancel()
	if err == nil {
		if l.conn == nil || *l.conn != ti.Connected {
			if err := l.event(map[string]any{"kind": "terminal_info", "trade_server_connected": ti.Connected, "build": ti.Build}); err != nil {
				return err
			}
			c := ti.Connected
			l.conn = &c
		}
		l.connected = ti.Connected
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	sec, err := term.Ping(pctx)
	cancel()
	if err == nil {
		l.serverTime = sec
	}
	return nil
}

// mask replaces the expected login in s by "<login>" (goldrec-e2e.sh's
// masking): the probe's output goes to logs and evidence.
func (p *probe) mask(s string) string {
	if p.cfg.ExpectLogin <= 0 {
		return s
	}
	return strings.ReplaceAll(s, strconv.FormatInt(p.cfg.ExpectLogin, 10), "<login>")
}

// liveDeadline is the end of the live budget.
func (p *probe) liveDeadline() time.Time { return p.cfg.Start.Add(p.cfg.LiveBudget) }

// settleNode returns the Terminal of node ExpectNode: term itself, or the one
// that follows a "default" node once the terminal has logged in (the EA says
// bye for "default" and connects as the login's node). Any other node, or no
// change within the budget, fails.
func (p *probe) settleNode(ctx context.Context, term *mt5.Terminal) (*mt5.Terminal, error) {
	const check = "live"
	for {
		h := term.Hello()
		if h.Node == p.cfg.ExpectNode {
			return term, nil
		}
		if h.Node != "default" {
			return term, failf(check, "the EA announced node %s, want %s (or default while the terminal logs in)", h.Node, p.cfg.ExpectNode)
		}
		p.printf("live: node default while the terminal logs in; waiting for node %s", p.cfg.ExpectNode)
		wctx, cancel := context.WithDeadline(ctx, p.liveDeadline())
		select {
		case <-term.Done():
		case <-wctx.Done():
			cancel()
			return term, failf(check, "the EA stayed on node default for the %v live budget (want node %s: the terminal never logged in)", p.cfg.LiveBudget, p.cfg.ExpectNode)
		}
		next, err := p.acc.Accept(wctx)
		cancel()
		if err != nil {
			return term, failf(check, "no terminal after node default's within the %v live budget (want node %s): %w", p.cfg.LiveBudget, p.cfg.ExpectNode, err)
		}
		p.printHello(next.Hello())
		term = next
	}
}

// live runs the live check on term, whose first tick (the cached quote,
// usually) was first. It keeps the symbol subscribed.
func (p *probe) live(ctx context.Context, term *mt5.Terminal, first mt5.Tick) error {
	const check = "live"
	l, err := newLiveLog(p.cfg.LiveDir)
	if err != nil {
		return failf(check, "live dir: %w", err)
	}
	defer l.close()
	h := term.Hello()
	latest := h
	var hellos chan *nats.Msg // nil (never ready) without NATS hellos to watch
	if p.nc != nil && h.Node != "" {
		hellos = make(chan *nats.Msg, 64)
		sub, err := p.nc.ChanSubscribe(natsbridge.HelloSubject(h.Node), hellos)
		if err != nil {
			return failf(check, "subscribe hellos: %w", err)
		}
		defer sub.Unsubscribe()
	}
	if err := l.price(p.cfg.Symbol, first); err != nil {
		return failf(check, "record: %w", err)
	}
	budget := time.NewTimer(time.Until(p.liveDeadline()))
	defer budget.Stop()
	poll := time.NewTicker(p.cfg.LivePoll)
	defer poll.Stop()
	var res record.LiveResult
	var firstLive time.Duration
	helloOK := func() bool {
		return h.Node == "" || latest.Login == p.cfg.ExpectLogin && latest.Server == p.cfg.ExpectServer
	}
	judge := func() (bool, error) {
		if err := l.poll(ctx, term, p.cfg.TickWait); err != nil {
			return false, failf(check, "record: %w", err)
		}
		res = record.CheckLive(record.LiveCheck{Dir: l.dir, ExpectLogin: p.cfg.ExpectLogin, ExpectServer: p.cfg.ExpectServer,
			MinFresh: p.cfg.LiveFresh, Conn: 1, MaxLag: p.cfg.MaxLag})
		if res.Fresh > 0 && firstLive == 0 {
			firstLive = time.Since(p.cfg.Start)
		}
		switch res.Reason {
		case "ok":
			return helloOK(), nil
		case "pending":
			return false, nil
		default: // wrong_account, fallback_server, stale_ticks, lagging, unclassified: definite
			return false, failf(check, "goldrec's live classifier: %s", res)
		}
	}
	for {
		done, err := judge()
		if err != nil {
			return err
		}
		if done {
			break
		}
	wait:
		for {
			select {
			case <-poll.C:
				break wait
			case tk, ok := <-term.Ticks():
				if !ok {
					return failf(check, "terminal closed: %v", term.Err())
				}
				if err := l.price(p.cfg.Symbol, tk); err != nil {
					return failf(check, "record: %w", err)
				}
			case m := <-hellos:
				var mh protocol.Hello
				if json.Unmarshal(m.Data, &mh) == nil && mh.Session == h.Session {
					latest = mh
				}
			case <-budget.C:
				if res.Reason == "ok" { // the classifier is satisfied, the hello is not
					return failf(check, "the EA's hello says login %d server %q, want the expected login (MT5_LOGIN) on %q (goldrec's live classifier: %s)",
						latest.Login, latest.Server, p.cfg.ExpectServer, res)
				}
				return failf(check, "no live %s tick within the %v live budget: goldrec's live classifier: %s", p.cfg.Symbol, p.cfg.LiveBudget, res)
			case <-ctx.Done():
				return failf(check, "%v", ctx.Err())
			}
		}
	}
	// Direct: no node and no heartbeat hello; the identity is account_info's.
	node, login, server, transport := h.Node, latest.Login, latest.Server, h.Transport
	if node == "" {
		node, login, server, transport = "-", l.login, l.server, "direct"
	}
	p.printf("live: ok login=%d server=%q node=%s transport=%s symbol=%s fresh=%d/%d first_live=%.1fs (budget %v); %s",
		login, server, node, transport, p.cfg.Symbol, res.Fresh, res.MinFresh, firstLive.Seconds(), p.cfg.LiveBudget, res)
	return nil
}
