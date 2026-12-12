// Command unsub shows that unsubscribe_ticks stops a stream. It subscribes to
// every -symbol, waits -after, then unsubscribes and watches -window seconds:
//
//	NATS_GO_PASS=secret go run ./examples/unsub -symbol BTCUSD -after 2s -window 3s
//
// The exit code is 0 when no tick arrives after the last unsubscribe and 1 when
// one does (the terminal still sends that symbol).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/condrove10/gomql5/examples/internal/conn"
)

func main() {
	var (
		o       conn.Options
		symbols = flag.String("symbol", "EURUSD", "symbol names, comma separated")
		after   = flag.Duration("after", 2*time.Second, "stream for this long before unsubscribing")
		window  = flag.Duration("window", 3*time.Second, "watch this long for a tick after the unsubscribe")
	)
	o.Register(flag.CommandLine)
	flag.Parse()
	if err := o.Validate(flag.CommandLine); err != nil {
		fmt.Fprintln(os.Stderr, "unsub:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	term, closeAll, err := o.Open(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer closeAll()

	names := splitSymbols(*symbols)
	if len(names) == 0 {
		fmt.Fprintln(os.Stderr, "unsub: -symbol wants at least one name")
		os.Exit(2)
	}
	for _, name := range names {
		if err := term.SubscribeTicks(ctx, name); err != nil {
			log.Fatalf("subscribe %s: %v", name, err)
		}
	}
	log.Printf("subscribed %s; unsubscribing in %s", strings.Join(names, ","), *after)

	timer := time.NewTimer(*after)
	defer timer.Stop()
	ticks := 0
	for streaming := true; streaming; {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			streaming = false
		case tk, ok := <-term.Ticks():
			if !ok {
				log.Fatalf("terminal closed: %v", term.Err())
			}
			ticks++
			fmt.Printf("tick %s bid=%v ask=%v\n", tk.Symbol, tk.Bid, tk.Ask)
		}
	}
	for _, name := range names {
		if err := term.UnsubscribeTicks(ctx, name); err != nil {
			log.Fatalf("unsubscribe %s: %v", name, err)
		}
	}
	log.Printf("%d ticks in %s; unsubscribed %s; watching %s", ticks, *after, strings.Join(names, ","), *window)

	wait := time.NewTimer(*window)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
			fmt.Printf("no tick in %s: unsubscribe holds\n", *window)
			return
		case tk, ok := <-term.Ticks():
			if !ok {
				log.Fatalf("terminal closed: %v", term.Err())
			}
			fmt.Fprintf(os.Stderr, "unsub: FAIL: tick for %s arrived after the unsubscribe\n", tk.Symbol)
			os.Exit(1)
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
