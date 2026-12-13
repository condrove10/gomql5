// Command stats prints one snapshot of the bridge: the EA hello, the terminal,
// the account, the symbol counts and the actions the terminal and the account
// allow. Use -json to read it from a script:
//
//	NATS_GO_PASS=secret go run ./examples/stats -symbol BTCUSD -json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/condrove10/gomql5/examples/internal/conn"
	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/protocol"
)

// snapshot is the whole output of one run.
type snapshot struct {
	Hello        protocol.Hello    `json:"hello"`
	Terminal     mt5.TerminalInfo  `json:"terminal"`
	Account      mt5.AccountInfo   `json:"account"`
	BrokerTimeS  int64             `json:"broker_time_s"`
	SymbolsTotal int               `json:"symbols_total"`
	Symbol       *mt5.SymbolInfo   `json:"symbol,omitempty"`
	Selected     int               `json:"symbols_selected"`
	Capabilities []conn.Capability `json:"capabilities"`
}

func main() {
	var (
		o      conn.Options
		symbol = flag.String("symbol", "EURUSD", "symbol whose quote the snapshot adds")
		asJSON = flag.Bool("json", false, "print one JSON object")
	)
	o.Register(flag.CommandLine)
	flag.Parse()
	if err := o.Validate(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, "stats:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	term, closeAll, err := o.Open(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer closeAll()

	ti, err := term.TerminalInfo(ctx)
	if err != nil {
		log.Fatal(err)
	}
	ai, err := term.AccountInfo(ctx)
	if err != nil {
		log.Fatal(err)
	}
	broker, err := term.Ping(ctx)
	if err != nil {
		log.Fatal(err)
	}
	total, err := term.SymbolsTotal(ctx, false)
	if err != nil {
		log.Fatal(err)
	}
	selected, err := term.SymbolsTotal(ctx, true)
	if err != nil {
		log.Fatal(err)
	}
	// The symbol read is optional: a broker may lack the name, and -json should
	// not fail for a field that only the text view shows.
	var si *mt5.SymbolInfo
	if *symbol != "" {
		got, err := term.SymbolInfo(ctx, *symbol)
		if err != nil {
			log.Printf("symbol %s: %v", *symbol, err)
		} else {
			si = &got
		}
	}

	s := snapshot{
		Hello: term.Hello(), Terminal: ti, Account: ai, BrokerTimeS: broker,
		SymbolsTotal: total, Selected: selected, Symbol: si,
		Capabilities: conn.Capabilities(ti, ai),
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(s); err != nil {
			log.Fatal(err)
		}
		return
	}

	h := s.Hello
	fmt.Printf("ea: version=%s build=%d login=%d server=%q node=%q session=%q transport=%q heartbeat_ms=%d\n",
		h.EAVersion, h.Build, h.Login, h.Server, h.Node, h.Session, h.Transport, h.HeartbeatMs)
	fmt.Printf("terminal: %s build=%d connected=%v trade_allowed=%v ea_trade_allowed=%v dlls=%v broker_time=%s\n",
		ti.Name, ti.Build, ti.Connected, ti.TradeAllowed, ti.EATradeAllowed, ti.DLLsAllowed,
		mt5.ServerTime(broker).Format("2006-01-02 15:04:05"))
	fmt.Printf("account: %d %s %s balance=%.2f equity=%.2f free=%.2f leverage=1:%d mode=%s\n",
		ai.Login, ai.Server, ai.Currency, ai.Balance, ai.Equity, ai.MarginFree, ai.Leverage, conn.TradeMode(ai.TradeMode))
	if si != nil {
		fmt.Printf("symbols: %d total, %d in Market Watch; %s spread=%d digits=%d vol min/step=%v/%v\n",
			total, selected, si.Name, si.Spread, si.Digits, si.VolumeMin, si.VolumeStep)
	} else {
		fmt.Printf("symbols: %d total, %d in Market Watch\n", total, selected)
	}
	fmt.Println("capabilities:")
	for _, c := range s.Capabilities {
		state := "allowed"
		if !c.Allowed {
			state = "not allowed"
		}
		fmt.Printf("  %-40s %-12s %s\n", c.Name, state, c.Why)
	}
	fmt.Printf("dropped ticks: %d\n", term.DroppedTicks())
}

// tradeMode names ACCOUNT_TRADE_MODE.
