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
)

// row is one output line, in table and JSON form.
type row struct {
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Path        string  `json:"path,omitempty"`
	Bid         float64 `json:"bid,omitempty"`
	Ask         float64 `json:"ask,omitempty"`
	Spread      int     `json:"spread,omitempty"`
	QuoteAgeS   float64 `json:"quote_age_s,omitempty"`
	Fresh       bool    `json:"fresh"`
	Error       string  `json:"error,omitempty"`
}

func main() {
	var (
		o        conn.Options
		group    = flag.String("group", "*", "broker symbol mask: the group argument of symbols_get")
		selected = flag.Bool("selected", false, "list only the symbols in Market Watch")
		fresh    = flag.Bool("fresh", false, "fetch each quote and show its age (one request per symbol)")
		limit    = flag.Int("limit", 40, "maximum symbols to print (0 = no limit)")
		asJSON   = flag.Bool("json", false, "print JSON lines instead of a table")
		freshAge = flag.Duration("fresh-age", 60*time.Second, "a quote is fresh when it is younger than this")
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
	if *limit > 0 && len(names) > *limit {
		names = names[:*limit]
	}
	if !*asJSON {
		fmt.Printf("%d %s for group %q\n", len(names), plural(len(names)), *group)
	}

	// The quote time is the broker clock, so age needs the broker's now, not
	// the local one (the broker offset is one to three hours).
	var brokerNow int64
	if *fresh {
		brokerNow, err = term.Ping(ctx)
		if err != nil {
			log.Fatal(err)
		}
	}

	rows := make([]row, 0, len(names))
	for _, name := range names {
		r := row{Name: name}
		if *fresh {
			// SymbolInfo carries the last quote without touching Market Watch;
			// SymbolInfoTick would need the symbol selected first.
			si, err := term.SymbolInfo(ctx, name)
			switch {
			case err != nil:
				r.Error = err.Error()
			case si.Time > 0:
				r.Bid, r.Ask, r.Spread = si.Bid, si.Ask, si.Spread
				r.QuoteAgeS = float64(brokerNow - si.Time)
				r.Fresh = r.QuoteAgeS <= freshAge.Seconds()
			}
		}
		rows = append(rows, r)
	}
	if *fresh {
		// A stale quote is the usual blocker on a weekend, so fresh first.
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].QuoteAgeS < rows[j].QuoteAgeS })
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
