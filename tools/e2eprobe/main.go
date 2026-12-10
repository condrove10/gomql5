// Command e2eprobe is the Go side of scripts/e2e.sh --check: it waits for a
// real GoBridge EA like examples/basic, prints the same hello and first-tick
// lines, then runs the checks asked for against the compiled EA:
//
//	large      copy_rates_from_pos with a result over 1 MiB (default 100000
//	           M1 bars, about 5 MB) within -large-timeout, decoded, followed
//	           by a ping. Catches a response builder that grows quadratically
//	           (it timed out) and a max_payload/MAX_FRAME below the response.
//	reconnect  (-transport nats) runs -disrupt (e2e.sh restarts the nats
//	           server), then: the old Terminal is closed with ErrClosed, the
//	           node comes back with a new session, no tick arrives during
//	           -quiet-hellos hellos (the EA cleared its tick subscriptions),
//	           and ticks resume after subscribing on the new Terminal.
//
// Each passed check prints "<check>: ok ...", then "probe: ok" (exit 0). A
// failure prints "probe: FAIL <check>: <reason>" (exit 1).
//
//	GOBRIDGE_TOKEN=t e2eprobe -listen 127.0.0.1:7788 -checks large
//	NATS_GO_USER=go NATS_GO_PASS=p e2eprobe -transport nats -nats-url nats://127.0.0.1:4222 \
//	    -checks large,reconnect -disrupt 'docker restart -t 10 my-nats'
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("e2eprobe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":7788", "address the EA connects to (-transport direct)")
	transport := fs.String("transport", "direct", "direct or nats")
	natsURL := fs.String("nats-url", nats.DefaultURL, "NATS server (-transport nats; user/pass from NATS_GO_USER/NATS_GO_PASS)")
	checks := fs.String("checks", "", "comma list: large, reconnect (empty: first tick only)")
	disrupt := fs.String("disrupt", "", "shell command that drops the EA's NATS connection (reconnect)")
	var cfg config
	fs.StringVar(&cfg.Symbol, "symbol", "EURUSD", "symbol for ticks and bars")
	fs.DurationVar(&cfg.AcceptWait, "accept-wait", 10*time.Minute, "wait for the EA's first hello")
	fs.DurationVar(&cfg.TickWait, "tick-wait", time.Minute, "wait for a tick after subscribe_ticks")
	fs.IntVar(&cfg.LargeCount, "large-count", 100000, "M1 bars asked for (large)")
	fs.IntVar(&cfg.LargeMinBytes, "large-min-bytes", 1<<20+1, "smallest accepted result in bytes (large)")
	fs.DurationVar(&cfg.LargeTimeout, "large-timeout", 30*time.Second, "one large round trip (large)")
	fs.DurationVar(&cfg.LargeWait, "large-wait", 2*time.Minute, "wait for enough history (large)")
	fs.DurationVar(&cfg.LargeRetry, "large-retry", 2*time.Second, "between attempts while the result is short (large)")
	fs.DurationVar(&cfg.ReconnectWait, "reconnect-wait", 3*time.Minute, "wait for the old terminal to close and the new session (reconnect)")
	fs.IntVar(&cfg.QuietHellos, "quiet-hellos", 3, "new-session hellos that must pass without a tick (reconnect)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	usage := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "e2eprobe: "+format+"\n", a...)
		return 2
	}
	if *checks != "" {
		for _, c := range strings.Split(*checks, ",") {
			switch c {
			case "large":
				cfg.Large = true
			case "reconnect":
				cfg.Reconnect = true
			default:
				return usage("-checks: unknown check %q (want large, reconnect)", c)
			}
		}
	}
	if cfg.Reconnect && (*transport != "nats" || *disrupt == "") {
		return usage("-checks reconnect needs -transport nats and -disrupt")
	}
	if *disrupt != "" {
		cmdline := *disrupt
		cfg.DisruptDesc = cmdline
		cfg.Disrupt = func(ctx context.Context) error {
			cmd := exec.CommandContext(ctx, "sh", "-c", cmdline)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	p := &probe{cfg: cfg, out: stdout}
	switch *transport {
	case "direct":
		s, err := mt5.Listen(*listen, mt5.Config{Token: os.Getenv("GOBRIDGE_TOKEN")})
		if err != nil {
			return fail(stdout, err)
		}
		p.acc = s
		p.logf("waiting for GoBridge EA on %s", s.Addr())
	case "nats":
		// The reconnect check restarts the server under this connection:
		// keep trying for as long as the check waits.
		opts := []nats.Option{nats.MaxReconnects(-1), nats.ReconnectWait(500 * time.Millisecond)}
		if u := os.Getenv("NATS_GO_USER"); u != "" {
			opts = append(opts, nats.UserInfo(u, os.Getenv("NATS_GO_PASS")))
		}
		nc, err := nats.Connect(*natsURL, opts...)
		if err != nil {
			return fail(stdout, err)
		}
		defer nc.Close()
		s, err := natsbridge.NewServer(nc, natsbridge.Config{})
		if err != nil {
			return fail(stdout, err)
		}
		p.acc, p.nc = s, nc
		p.logf("waiting for GoBridge EA on NATS %s", nc.ConnectedUrlRedacted())
	default:
		return usage("-transport %q: want direct or nats", *transport)
	}
	defer p.acc.Close()
	if err := p.run(ctx); err != nil {
		return fail(stdout, err)
	}
	return 0
}

func fail(w io.Writer, err error) int {
	fmt.Fprintf(w, "probe: FAIL %v\n", err)
	return 1
}
