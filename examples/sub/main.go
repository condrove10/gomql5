// Command sub subscribes to one or more symbols and writes each tick as one
// JSON line, so a shell pipeline or another program can read the stream:
//
//	NATS_GO_PASS=secret go run ./examples/sub -symbol BTCUSD,XAUUSD -n 5
//
// Use -n 0 and -duration 0 to stream until Ctrl-C.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"

	"github.com/condrove10/gomql5/examples/internal/conn"
)

// line is one tick on standard output.
type line struct {
	Symbol string  `json:"symbol"`
	TimeMs int64   `json:"time_msc"`
	Bid    float64 `json:"bid"`
	Ask    float64 `json:"ask"`
	Last   float64 `json:"last,omitempty"`
	Volume uint64  `json:"volume,omitempty"`
	RecvMs int64   `json:"recv_ms,omitempty"`
}

func main() {
	var (
		o        conn.Options
		symbols  = flag.String("symbol", "EURUSD", "symbol names, comma separated")
		n        = flag.Int("n", 0, "ticks to print before exiting (0 = until Ctrl-C or -duration)")
		duration = flag.Duration("duration", 0, "stop after this long (0 = no limit)")
	)
	o.Register(flag.CommandLine)
	flag.Parse()
	if err := o.Validate(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, "sub:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	term, closeAll, err := o.Open(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer closeAll()

	list := splitSymbols(*symbols)
	if len(list) == 0 {
		fmt.Fprintln(os.Stderr, "sub: -symbol wants at least one name")
		os.Exit(2)
	}
	for _, name := range list {
		if err := term.SubscribeTicks(ctx, name); err != nil {
			log.Fatalf("subscribe %s: %v", name, err)
		}
		log.Printf("subscribed %s", name)
	}

	enc := json.NewEncoder(os.Stdout)
	seen := 0
	for {
		select {
		case <-ctx.Done():
			return
		case tk, ok := <-term.Ticks():
			if !ok {
				log.Fatalf("terminal closed: %v", term.Err())
			}
			l := line{Symbol: tk.Symbol, TimeMs: tk.TimeMsc, Bid: tk.Bid, Ask: tk.Ask, Last: tk.Last, Volume: tk.Volume}
			if !tk.ReceivedAt.IsZero() {
				l.RecvMs = tk.ReceivedAt.UnixMilli()
			}
			if err := enc.Encode(l); err != nil {
				log.Fatal(err)
			}
			seen++
			if *n > 0 && seen >= *n {
				return
			}
		}
	}
}

// splitSymbols trims the names and drops the empty ones.
func splitSymbols(s string) []string {
	out := make([]string, 0, 4)
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
