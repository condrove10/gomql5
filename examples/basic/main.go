// Command basic waits for a GoBridge EA, prints account and market data, and
// streams ticks. With -trade it opens and closes a minimum-volume position:
// use a DEMO account.
//
// By default (-transport nats) it finds the EA through a NATS server
// (docs/protocol.md, "NATS transport"); the NATS user and password come from
// NATS_GO_USER (default go, the user docker/nats/nats.conf names) and
// NATS_GO_PASS:
//
//	NATS_GO_PASS=secret go run ./examples/basic -nats-url nats://127.0.0.1:4222 -symbol EURUSD
//
// -transport direct is the opt-in alternative: the EA dials -listen (not set
// with nats: a usage error) and presents GOBRIDGE_TOKEN:
//
//	GOBRIDGE_TOKEN=secret go run ./examples/basic -transport direct -listen :7788 -symbol EURUSD
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
)

// acceptor is what main needs from mt5.Server and natsbridge.Server.
type acceptor interface {
	Accept(ctx context.Context) (*mt5.Terminal, error)
	Close() error
}

// options are the command line flags.
type options struct {
	listen, symbol     string
	trade              bool
	ticks              int
	transport, natsURL string
}

func parseFlags(fs *flag.FlagSet, args []string) (options, error) {
	var o options
	fs.StringVar(&o.listen, "listen", ":7788", "with -transport direct only: address the GoBridge EA dials; setting it with -transport nats is a usage error")
	fs.StringVar(&o.symbol, "symbol", "EURUSD", "symbol to query")
	fs.BoolVar(&o.trade, "trade", false, "open and close a min-volume position (DEMO only)")
	fs.IntVar(&o.ticks, "ticks", 10, "ticks to stream before exiting (0 = until Ctrl-C)")
	fs.StringVar(&o.transport, "transport", "nats", "how the EA reaches Go: nats (both meet on -nats-url) or direct (EA dials -listen)")
	fs.StringVar(&o.natsURL, "nats-url", nats.DefaultURL, "NATS server for -transport nats (user NATS_GO_USER, default go; password NATS_GO_PASS)")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	listenSet := false
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	if o.transport == "nats" && listenSet {
		return o, fmt.Errorf("-listen is for -transport direct; with -transport nats the EA reaches the example through -nats-url")
	}
	return o, nil
}

// open starts the Go side of the transport o names; closeFn releases what
// open made beyond the acceptor (the NATS connection).
func open(o options) (srv acceptor, closeFn func(), err error) {
	switch o.transport {
	case "nats":
		user := os.Getenv("NATS_GO_USER")
		if user == "" {
			user = "go"
		}
		nc, err := nats.Connect(o.natsURL, nats.UserInfo(user, os.Getenv("NATS_GO_PASS")))
		if err != nil {
			return nil, nil, err
		}
		s, err := natsbridge.NewServer(nc, natsbridge.Config{})
		if err != nil {
			nc.Close()
			return nil, nil, err
		}
		log.Printf("waiting for GoBridge EA on NATS %s", nc.ConnectedUrlRedacted())
		return s, nc.Close, nil
	case "direct":
		s, err := mt5.Listen(o.listen, mt5.Config{Token: os.Getenv("GOBRIDGE_TOKEN")})
		if err != nil {
			return nil, nil, err
		}
		log.Printf("waiting for GoBridge EA on %s", s.Addr())
		return s, func() {}, nil
	default:
		return nil, nil, fmt.Errorf("-transport %q: want nats or direct", o.transport)
	}
}

func main() {
	o, err := parseFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "basic:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	srv, closeConn, err := open(o)
	if err != nil {
		log.Fatal(err)
	}
	defer closeConn()
	defer srv.Close()

	term, err := srv.Accept(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer term.Close()
	h := term.Hello()
	log.Printf("EA %s connected: login=%d server=%q build=%d", h.EAVersion, h.Login, h.Server, h.Build)
	if h.Node != "" {
		log.Printf("NATS node=%s session=%s transport=%s", h.Node, h.Session, h.Transport)
	}

	ti, err := term.TerminalInfo(ctx)
	check(err)
	fmt.Printf("terminal: %s build %d connected=%v algo-trading=%v\n", ti.Name, ti.Build, ti.Connected, ti.TradeAllowed && ti.EATradeAllowed)

	ai, err := term.AccountInfo(ctx)
	check(err)
	fmt.Printf("account %d (%s) %s balance=%.2f equity=%.2f leverage=1:%d\n",
		ai.Login, ai.Server, ai.Currency, ai.Balance, ai.Equity, ai.Leverage)

	si, err := term.SymbolInfo(ctx, o.symbol)
	check(err)
	fmt.Printf("%s: digits=%d bid=%v ask=%v vol min/step=%v/%v\n", si.Name, si.Digits, si.Bid, si.Ask, si.VolumeMin, si.VolumeStep)

	rates, err := term.CopyRatesFromPos(ctx, o.symbol, mt5.TimeframeH1, 0, 5)
	check(err)
	for _, r := range rates {
		fmt.Printf("  %s O=%v H=%v L=%v C=%v\n", mt5.ServerTime(r.Time).Format("2006-01-02 15:04"), r.Open, r.High, r.Low, r.Close)
	}

	if o.trade {
		demoTrade(ctx, term, ai, si)
	}

	check(term.SubscribeTicks(ctx, o.symbol))
	for n := 0; o.ticks == 0 || n < o.ticks; n++ {
		select {
		case tk, ok := <-term.Ticks():
			if !ok {
				log.Fatalf("terminal closed: %v", term.Err())
			}
			fmt.Printf("tick %s %s bid=%v ask=%v\n", tk.Symbol, mt5.ServerTimeMsc(tk.TimeMsc).Format("15:04:05.000"), tk.Bid, tk.Ask)
		case <-ctx.Done():
			return
		}
	}
}

func demoTrade(ctx context.Context, term *mt5.Terminal, ai mt5.AccountInfo, si mt5.SymbolInfo) {
	if ai.TradeMode != mt5.AccountTradeModeDemo {
		log.Fatal("-trade refused: account is not a demo account")
	}
	req := mt5.TradeRequest{
		Action: mt5.TradeActionDeal, Symbol: si.Name, Volume: si.VolumeMin,
		Type: mt5.OrderTypeBuy, TypeFilling: fillingFor(si), Deviation: 20,
		Magic: 424242, Comment: "gomql5 example",
	}
	chk, err := term.OrderCheck(ctx, req)
	check(err)
	fmt.Printf("order_check: retcode=%d %s margin=%.2f\n", chk.Retcode, chk.Comment, chk.Margin)

	res, err := term.OrderSend(ctx, req)
	check(err)
	fmt.Printf("buy: retcode=%d order=%d deal=%d price=%v %s\n", res.Retcode, res.Order, res.Deal, res.Price, res.Comment)
	if res.Retcode != mt5.TradeRetcodeDone {
		return
	}
	time.Sleep(time.Second)
	pos, err := term.PositionsGet(ctx, mt5.Filter{Symbol: si.Name})
	check(err)
	for _, p := range pos {
		if p.Magic != 424242 {
			continue
		}
		cl := req
		cl.Type, cl.Position, cl.Volume = mt5.OrderTypeSell, p.Ticket, p.Volume
		r, err := term.OrderSend(ctx, cl)
		check(err)
		fmt.Printf("close #%d: retcode=%d %s\n", p.Ticket, r.Retcode, r.Comment)
	}
}

// fillingFor picks a filling mode the symbol allows (SYMBOL_FILLING_MODE bit flags).
func fillingFor(si mt5.SymbolInfo) mt5.OrderFilling {
	switch {
	case si.FillingMode&1 != 0:
		return mt5.OrderFillingFok
	case si.FillingMode&2 != 0:
		return mt5.OrderFillingIoc
	default:
		return mt5.OrderFillingReturn
	}
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
