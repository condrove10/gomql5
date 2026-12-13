// Command symbols lists the broker's symbols and, with -fresh, the age of each
// quote. Use it to find a symbol that trades now, for example a crypto symbol
// at the weekend:
//
//	NATS_GO_PASS=secret go run ./examples/symbols -group '*BTC*' -fresh
//
// The group is a broker mask: "*" is every symbol, "Forex*" a path prefix and
// "*USD*" a name part. -selected limits the list to symbols in Market Watch.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sort"
	"time"

	"github.com/condrove10/gomql5/examples/internal/conn"
	"github.com/condrove10/gomql5/mt5"
)

// row is one output line, in table and JSON form.
type row struct {
	Name      string  `json:"name"`
	Bid       float64 `json:"bid,omitempty"`
	Ask       float64 `json:"ask,omitempty"`
	Spread    int     `json:"spread,omitempty"`
	QuoteAgeS float64 `json:"quote_age_s,omitempty"`
	Fresh     bool    `json:"fresh"`
	Error     string  `json:"error,omitempty"`
}

func main() {
	var (
		o        conn.Options
		group    = flag.String("group", "*", "broker symbol mask: the group argument of symbols_get")
		selected = flag.Bool("selected", false, "list only the symbols in Market Watch")
		limit    = flag.Int("limit", 40, "rows to print after the sort (0 = no limit); -fresh still probes the whole group")
		asJSON   = flag.Bool("json", false, "print JSON lines instead of a table")
		fresh    = flag.Bool("fresh", false, "probe each symbol's quote: subscribe, wait -probe, unsubscribe")
		freshAge = flag.Duration("fresh-age", 60*time.Second, "a quote is fresh when it is younger than this")
		probe    = flag.Duration("probe", 3*time.Second, "how long -fresh waits for ticks")
	)
	o.Register(flag.CommandLine)
	flag.Parse()
	if err := o.Validate(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, "symbols:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	term, closeAll, err := o.Open(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer closeAll()

	names, err := term.SymbolsGet(ctx, *group, *selected)
	if err != nil {
		log.Fatal(err)
	}
	sort.Strings(names)

	rows := make([]row, 0, len(names))
	if !*fresh {
		for _, name := range names {
			rows = append(rows, row{Name: name})
		}
	} else {
		// The terminal refreshes a quote only while something streams the
		// symbol, so -fresh subscribes to the whole group, collects the ticks
		// for -probe, then unsubscribes. The age is the broker clock minus the
		// tick time: two broker values, no local clock.
		brokerNow, err := term.Ping(ctx)
		if err != nil {
			log.Fatal(err)
		}
		for _, name := range names {
			if err := term.SubscribeTicks(ctx, name); err != nil {
				rows = append(rows, row{Name: name, Error: err.Error()})
			}
		}
		latest := make(map[string]mt5.Tick, len(names))
		deadline := time.After(*probe)
	collect:
		for {
			select {
			case <-ctx.Done():
				break collect
			case <-deadline:
				break collect
			case tk, ok := <-term.Ticks():
				if !ok {
					break collect
				}
				latest[tk.Symbol] = tk
			}
		}
		for _, name := range names {
			if err := term.UnsubscribeTicks(ctx, name); err != nil {
				log.Printf("unsubscribe %s: %v", name, err)
			}
			r := row{Name: name}
			tk, ok := latest[name]
			switch {
			case !ok:
				r.Error = "no tick in the probe window"
			default:
				r.Bid, r.Ask = tk.Bid, tk.Ask
				r.QuoteAgeS = float64(brokerNow) - float64(tk.TimeMsc)/1000
				if r.QuoteAgeS < 0 { // the two broker clocks can differ by seconds
					r.QuoteAgeS = 0
				}
				r.Fresh = r.QuoteAgeS <= freshAge.Seconds()
			}
			rows = append(rows, r)
		}
	}
	if *fresh {
		// A stale quote is the usual blocker on a weekend, so fresh first and
		// a missing quote last. Age 0 means "no quote", not "very fresh".
		sort.SliceStable(rows, func(i, j int) bool {
			if (rows[i].Bid > 0) != (rows[j].Bid > 0) {
				return rows[i].Bid > 0
			}
			return rows[i].QuoteAgeS < rows[j].QuoteAgeS
		})
	}
	// The limit keeps the first rows of the sorted list, so -fresh shows the
	// freshest symbols of the whole group, not of an alphabetical prefix.
	if *limit > 0 && len(rows) > *limit {
		rows = rows[:*limit]
	}
	if !*asJSON {
		fmt.Printf("%d %s for group %q\n", len(rows), plural(len(rows)), *group)
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		for _, r := range rows {
			if err := enc.Encode(r); err != nil {
				log.Fatal(err)
			}
		}
		return
	}
	for _, r := range rows {
		if *fresh {
			age := "no quote"
			if r.QuoteAgeS > 0 || r.Bid > 0 {
				age = fmt.Sprintf("%7.1fs", r.QuoteAgeS)
				if r.Fresh {
					age += " fresh"
				}
			}
			fmt.Printf("%-14s bid=%-12v ask=%-12v age=%s %s\n", r.Name, r.Bid, r.Ask, age, r.Error)
			continue
		}
		fmt.Println(r.Name)
	}
}

// plural picks the word for a count.
func plural(n int) string {
	if n == 1 {
		return "symbol"
	}
	return "symbols"
}
