// Command tui shows one live terminal in a full-screen view: the EA hello, the
// account, the actions the terminal allows, a symbol board with subscribed
// symbols, and the newest ticks.
//
//	NATS_GO_PASS=secret go run ./examples/tui -symbols BTCUSD,XAUUSD
//
// Keys: j/k or up/down move, s subscribe, u unsubscribe, a subscribe every
// listed symbol, x unsubscribe every symbol, r refresh, q quit. A subscription
// is a terminal-side action, so it keeps running after the command exits only
// through the EA; this command unsubscribes what it subscribed when it exits.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/condrove10/gomql5/examples/internal/conn"
	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/protocol"
)

const tickTail = 8 // newest ticks on screen

// quote is the last quote of one symbol on the board.
type quote struct {
	Bid  float64
	Ask  float64
	AgeS float64
	Err  string
	At   time.Time
}

// model is the whole screen state. It holds no lock: only Update changes it.
type model struct {
	ctx  context.Context
	term *mt5.Terminal

	hello   protocol.Hello
	ti      mt5.TerminalInfo
	ai      mt5.AccountInfo
	caps    []conn.Capability
	brokerS int64
	drops   uint64

	symbols                    []string
	board                      map[string]quote
	subs                       map[string]bool // what the EA streams now
	added                      map[string]bool // what this screen subscribed
	pendingBoard, pendingStats bool
	idx                        int
	ticks                      []mt5.Tick
	note                       string
	err                        error
	width                      int
	height                     int
	quit                       bool
}

// msg types from the commands.
type (
	tickMsg   mt5.Tick
	closedMsg struct{ err error }
	statsMsg  struct {
		ti      mt5.TerminalInfo
		ai      mt5.AccountInfo
		brokerS int64
		drops   uint64
		err     error
	}
	boardMsg struct {
		q   map[string]quote
		err error
	}
	noteMsg struct {
		text string
		sub  string          // one symbol, when the action was for one
		on   bool            // subscribe (else unsubscribe) for sub and all
		ok   map[string]bool // per symbol result of a batch
		err  error
	}
	tickTimerMsg struct{}
)

func main() { os.Exit(realMain()) }

// realMain runs the screen and returns the exit code, so every defer (cleanup,
// close, signal stop) runs before the process exits.
func realMain() int {
	var (
		o       conn.Options
		symbols = flag.String("symbols", "", "symbols on the board, comma separated (default: Market Watch, else the first 15)")
		sub     = flag.String("subscribe", "", "symbols to subscribe at start, comma separated (default: none)")
	)
	o.Register(flag.CommandLine)
	flag.Parse()
	if err := o.Validate(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, "tui:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	term, closeAll, err := o.Open(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tui:", err)
		return 1
	}
	defer closeAll()

	m := &model{
		ctx: ctx, term: term,
		board: map[string]quote{}, subs: map[string]bool{}, added: map[string]bool{},
	}
	if err := m.load(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "tui:", err)
		return 1
	}
	for _, name := range split(*symbols) {
		if !m.has(name) {
			m.symbols = append(m.symbols, name)
		}
	}
	for _, name := range split(*sub) {
		if err := term.SubscribeTicks(ctx, name); err != nil {
			fmt.Fprintf(os.Stderr, "tui: subscribe %s: %v\n", name, err)
			return 1
		}
		m.subs[name] = true
		m.added[name] = true
	}
	// On exit remove the subscriptions this screen made; ones it found stay.
	defer m.cleanup()

	if _, err := tea.NewProgram(m).Run(); err != nil {
		fmt.Fprintln(os.Stderr, "tui:", err)
		return 1
	}
	return 0
}

// load reads the hello, terminal, account and board once, before the screen
// starts: nothing in View or Update makes a request.
func (m *model) load(ctx context.Context) error {
	m.hello = m.term.Hello()
	ti, err := m.term.TerminalInfo(ctx)
	if err != nil {
		return err
	}
	ai, err := m.term.AccountInfo(ctx)
	if err != nil {
		return err
	}
	ping, err := m.term.Ping(ctx)
	if err != nil {
		return err
	}
	m.ti, m.ai, m.brokerS = ti, ai, ping
	m.caps = conn.Capabilities(ti, ai)

	if len(m.symbols) == 0 {
		names, err := m.term.SymbolsGet(ctx, "*", true)
		if err != nil || len(names) == 0 {
			names, err = m.term.SymbolsGet(ctx, "*", false)
			if err != nil {
				return err
			}
		}
		sort.Strings(names)
		if len(names) > 15 {
			names = names[:15]
		}
		m.symbols = names
	}
	return nil
}

func (m *model) has(name string) bool {
	for _, s := range m.symbols {
		if s == name {
			return true
		}
	}
	return false
}

// cleanup removes the subscriptions this screen made and leaves the others.
func (m *model) cleanup() {
	for name := range m.added {
		_ = m.term.UnsubscribeTicks(context.Background(), name)
	}
}

// Init starts the three streams of the screen: ticks, the board and the stats.
func (m *model) Init() tea.Cmd {
	return tea.Batch(m.waitTick(), m.refreshBoard(), tea.Tick(time.Second, func(time.Time) tea.Msg { return tickTimerMsg{} }))
}

// waitTick turns the terminal's tick channel into a message.
func (m *model) waitTick() tea.Cmd {
	return func() tea.Msg {
		tk, ok := <-m.term.Ticks()
		if !ok {
			return closedMsg{err: m.term.Err()}
		}
		return tickMsg(tk)
	}
}

// startBoard asks for the board unless a read is already on the way, so slow
// calls do not pile up.
func (m *model) startBoard() tea.Cmd {
	if m.pendingBoard {
		return nil
	}
	m.pendingBoard = true
	return m.refreshBoard()
}

// startStats is startBoard for the stats.
func (m *model) startStats() tea.Cmd {
	if m.pendingStats {
		return nil
	}
	m.pendingStats = true
	return m.refreshStats()
}

// refreshBoard asks the terminal for the quote of every symbol on the board.
func (m *model) refreshBoard() tea.Cmd {
	names := append([]string(nil), m.symbols...)
	term := m.term
	ctx := m.ctx
	return func() tea.Msg {
		q := make(map[string]quote, len(names))
		// SymbolInfo works without Market Watch and carries the broker's quote
		// time; the age is broker now minus that time.
		now, err := term.Ping(ctx)
		if err != nil {
			return boardMsg{err: err}
		}
		for _, name := range names {
			si, err := term.SymbolInfo(ctx, name)
			if err != nil {
				q[name] = quote{Err: err.Error()}
				continue
			}
			r := quote{Bid: si.Bid, Ask: si.Ask, At: time.Now()}
			if si.Time > 0 {
				r.AgeS = float64(now - si.Time)
			}
			q[name] = r
		}
		return boardMsg{q: q}
	}
}

// refreshStats re-reads the terminal and account flags.
func (m *model) refreshStats() tea.Cmd {
	term := m.term
	ctx := m.ctx
	return func() tea.Msg {
		ti, err := term.TerminalInfo(ctx)
		if err != nil {
			return statsMsg{err: err}
		}
		ai, err := term.AccountInfo(ctx)
		if err != nil {
			return statsMsg{err: err}
		}
		ping, err := term.Ping(ctx)
		if err != nil {
			return statsMsg{err: err}
		}
		return statsMsg{ti: ti, ai: ai, brokerS: ping, drops: term.DroppedTicks()}
	}
}

// sub subscribes or unsubscribes one symbol, in the background.
func (m *model) setSub(name string, on bool) tea.Cmd {
	term := m.term
	ctx := m.ctx
	return func() tea.Msg {
		var err error
		verb := "subscribed"
		if on {
			err = term.SubscribeTicks(ctx, name)
		} else {
			err = term.UnsubscribeTicks(ctx, name)
			verb = "unsubscribed"
		}
		if err != nil {
			return noteMsg{text: fmt.Sprintf("%s %s failed", verb, name), err: err}
		}
		return noteMsg{text: verb + " " + name, sub: name, on: on, ok: map[string]bool{name: true}}
	}
}

// setSubAll subscribes or unsubscribes every symbol on the board and reports
// one result per symbol, so a partial batch still updates the screen.
func (m *model) setSubAll(on bool) tea.Cmd {
	names := append([]string(nil), m.symbols...)
	return func() tea.Msg {
		ok := make(map[string]bool, len(names))
		var firstErr error
		for _, name := range names {
			var err error
			if on {
				err = m.term.SubscribeTicks(m.ctx, name)
			} else {
				err = m.term.UnsubscribeTicks(m.ctx, name)
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", name, err)
				}
				continue
			}
			ok[name] = true
		}
		verb := "subscribed"
		if !on {
			verb = "unsubscribed"
		}
		return noteMsg{text: fmt.Sprintf("%s %d of %d symbols", verb, len(ok), len(names)), on: on, ok: ok, err: firstErr}
	}
}

// Update handles the messages and the keys.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tickMsg:
		m.err = nil
		m.ticks = append(m.ticks, mt5.Tick(msg))
		if len(m.ticks) > tickTail {
			m.ticks = m.ticks[len(m.ticks)-tickTail:]
		}
		return m, m.waitTick()
	case closedMsg:
		m.err = msg.err
		return m, nil
	case boardMsg:
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.board = msg.q
		m.pendingBoard = false
		m.err = nil
		return m, nil
	case statsMsg:
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.ti, m.ai, m.brokerS, m.drops = msg.ti, msg.ai, msg.brokerS, msg.drops
		m.caps = conn.Capabilities(msg.ti, msg.ai)
		m.pendingStats = false
		m.err = nil
		return m, nil
	case noteMsg:
		m.note = msg.text
		if msg.err != nil {
			m.note += ": " + msg.err.Error()
		}
		for name, done := range msg.ok {
			if !done {
				continue
			}
			if msg.on {
				m.subs[name] = true
				m.added[name] = true
			} else {
				delete(m.subs, name)
				delete(m.added, name)
			}
		}
		if msg.sub != "" && msg.err == nil {
			if msg.on {
				m.subs[msg.sub] = true
				m.added[msg.sub] = true
			} else {
				delete(m.subs, msg.sub)
				delete(m.added, msg.sub)
			}
		}
		return m, nil
	case tickTimerMsg:
		cmds := []tea.Cmd{tea.Tick(time.Second, func(time.Time) tea.Msg { return tickTimerMsg{} })}
		for _, c := range []tea.Cmd{m.startBoard(), m.startStats()} {
			if c != nil {
				cmds = append(cmds, c)
			}
		}
		return m, tea.Batch(cmds...)
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	return m, nil
}

// key applies one key press.
func (m *model) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "q", "esc", "ctrl+c":
		return m, tea.Quit
	case "j", "down":
		if m.idx < len(m.symbols)-1 {
			m.idx++
		}
	case "k", "up":
		if m.idx > 0 {
			m.idx--
		}
	case "r":
		m.note = "refreshed"
		return m, tea.Batch(m.refreshBoard(), m.refreshStats())
	case "s", "u":
		if len(m.symbols) == 0 {
			return m, nil
		}
		name := m.symbols[m.idx]
		return m, m.setSub(name, k.String() == "s")
	case "a", "x":
		return m, m.setSubAll(k.String() == "a")
	}
	return m, nil
}

// View draws the screen from state only.
func (m *model) View() tea.View {
	var b strings.Builder
	h := m.hello
	fmt.Fprintf(&b, "GoBridge terminal  %s %s build %d  node %s  transport %s\n",
		strings.TrimSpace(h.Server), strings.TrimSpace(h.EAVersion), h.Build, dash(h.Node), dash(h.Transport))
	fmt.Fprintf(&b, "login %d  %s  balance %.2f  equity %.2f  free %.2f  leverage 1:%d  mode %s\n",
		m.ai.Login, m.ai.Currency, m.ai.Balance, m.ai.Equity, m.ai.MarginFree, m.ai.Leverage, conn.TradeMode(m.ai.TradeMode))
	fmt.Fprintf(&b, "terminal %s  connected %v  trade %v  ea-trade %v  broker %s  dropped %d  %s\n",
		strings.TrimSpace(m.ti.Name), m.ti.Connected, m.ti.TradeAllowed, m.ti.EATradeAllowed,
		mt5.ServerTime(m.brokerS).Format("15:04:05"), m.drops, m.note)
	b.WriteString("\nactions:\n")
	for _, c := range m.caps {
		state := "yes"
		if !c.Allowed {
			state = "no "
		}
		fmt.Fprintf(&b, "  %s  %-42s %s\n", state, c.Name, c.Why)
	}
	b.WriteString("\nsymbols:\n")
	for i, name := range m.symbols {
		mark := " "
		if i == m.idx {
			mark = ">"
		}
		sub := " "
		if m.subs[name] {
			sub = "*"
		}
		q := m.board[name]
		age := "-"
		if q.Err != "" {
			age = "err"
		} else if q.AgeS > 0 {
			age = fmt.Sprintf("%.0fs", q.AgeS)
		}
		fmt.Fprintf(&b, "%s%s %-14s %12.5f  %12.5f  %6s\n", mark, sub, name, q.Bid, q.Ask, age)
	}
	b.WriteString("\nticks:\n")
	if len(m.ticks) == 0 {
		b.WriteString("  (none yet: press s to subscribe)\n")
	}
	for _, tk := range m.ticks {
		fmt.Fprintf(&b, "  %-12s %s  bid %v  ask %v\n", tk.Symbol,
			mt5.ServerTimeMsc(tk.TimeMsc).Format("15:04:05.000"), tk.Bid, tk.Ask)
	}
	b.WriteString("\nkeys: j/k move  s sub  u unsub  a all  x none  r refresh  q quit")
	if m.err != nil {
		fmt.Fprintf(&b, "\nconnection: %v", m.err)
	}
	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

// dash shows a dash for an empty field.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// split trims the names and drops the empty ones.
func split(s string) []string {
	out := make([]string, 0, 4)
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// tradeMode names ACCOUNT_TRADE_MODE.
