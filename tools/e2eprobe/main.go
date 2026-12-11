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
//	clients    (-transport nats) a second Go client (its own connection and
//	           natsbridge.Server) gets the same node and session; its
//	           discover clears the first one's tick subscription (decision
//	           2c: one Go process controls them), so its subscribe_ticks
//	           brings a tick, to both clients; after that the set is the
//	           EA's, shared: the first one's subscribe_ticks brings none, the
//	           second one's unsubscribe_ticks("") removes it. Needs an
//	           unchanging quote (no account).
//	restart    (-transport nats) the Go side restarts (connection and Server
//	           closed, new ones opened): the EA is found again as the same
//	           session, and its discover cleared the dead process's
//	           subscriptions (decision 2c): no tick for -quiet-hellos hellos,
//	           a tick right after subscribe_ticks, none after a repeated one.
//	node       (-transport nats) runs -set-login with each of -node-logins on
//	           stdin (e2e.sh --check node: the EA built with
//	           GOBRIDGE_E2E_LOGIN_FILE reads it as the login). For
//	           every node id change: bye for the old node and session before
//	           the new node's hello, the old Terminal closed with ErrClosed
//	           within -bye-close, the new node accepted with a new session
//	           and the same transport, no tick for -quiet-hellos hellos, a tick
//	           after subscribe_ticks.
//
// Each passed check prints "<check>: ok ...", then "probe: ok" (exit 0). A
// failure prints "probe: FAIL <check>: <reason>" (exit 1).
//
//	GOBRIDGE_TOKEN=t e2eprobe -listen 127.0.0.1:7788 -checks large
//	NATS_GO_USER=go NATS_GO_PASS=p e2eprobe -transport nats -nats-url nats://127.0.0.1:4222 \
//	    -checks large,reconnect -disrupt 'docker restart -t 10 my-nats'
//	e2eprobe -transport nats -checks node,clients,restart \
//	    -set-login 'docker exec -i my-mt5 sh -c "cat >/path/login.txt"'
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
	checks := fs.String("checks", "", "comma list: large, clients, restart, node, reconnect (empty: first tick only)")
	disrupt := fs.String("disrupt", "", "shell command that drops the EA's NATS connection (reconnect)")
	setLogin := fs.String("set-login", "", "shell command that makes the EA see the login written to its stdin (node)")
	nodeLogins := fs.String("node-logins", "424242,777001,0", "logins -set-login sets in turn, 0 = logged out (node)")
	var cfg config
	fs.StringVar(&cfg.Symbol, "symbol", "EURUSD", "symbol for ticks and bars")
	fs.DurationVar(&cfg.AcceptWait, "accept-wait", 10*time.Minute, "wait for the EA's first hello")
	fs.DurationVar(&cfg.TickWait, "tick-wait", time.Minute, "wait for a tick after subscribe_ticks")
	fs.IntVar(&cfg.LargeCount, "large-count", 100000, "M1 bars asked for (large)")
	fs.IntVar(&cfg.LargeMinBytes, "large-min-bytes", 1<<20+1, "smallest accepted result in bytes (large)")
	fs.DurationVar(&cfg.LargeTimeout, "large-timeout", 30*time.Second, "one large round trip (large)")
	fs.DurationVar(&cfg.LargeWait, "large-wait", 2*time.Minute, "wait for enough history (large)")
	fs.DurationVar(&cfg.LargeRetry, "large-retry", 2*time.Second, "between attempts while the result is short (large)")
	fs.BoolVar(&cfg.LargeRefused, "large-refused", false, "the EA's MAX_FRAME (direct) or the server's max_payload (nats) is below the response on purpose: large passes only on the EA's \"response too large\" error within -large-timeout, then a ping (large)")
	fs.DurationVar(&cfg.ReconnectWait, "reconnect-wait", 3*time.Minute, "wait for the old terminal to close and the new session (reconnect)")
	fs.DurationVar(&cfg.DiscoverWithin, "discover-within", time.Second, "the discover reply must come this soon after a heartbeat hello; keep well under the EA's InpHeartbeatMs (clients, restart)")
	fs.IntVar(&cfg.QuietHellos, "quiet-hellos", 3, "hellos that must pass without a tick (clients, restart, node, reconnect)")
	fs.DurationVar(&cfg.NodeWait, "node-wait", time.Minute, "per login: the old node's bye and the new node's terminal (node)")
	fs.DurationVar(&cfg.ByeClose, "bye-close", 2*time.Second, "the old terminal must close this soon after its bye (node)")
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
			case "clients":
				cfg.Clients = true
			case "restart":
				cfg.Restart = true
			case "node":
				cfg.Node = true
			default:
				return usage("-checks: unknown check %q (want large, clients, restart, node, reconnect)", c)
			}
		}
	}
	if cfg.LargeRefused && !cfg.Large {
		return usage("-large-refused needs -checks large")
	}
	if cfg.Reconnect && (*transport != "nats" || *disrupt == "") {
		return usage("-checks reconnect needs -transport nats and -disrupt")
	}
	if (cfg.Clients || cfg.Restart || cfg.Node) && *transport != "nats" {
		return usage("-checks clients, restart and node need -transport nats")
	}
	if cfg.Node {
		if *setLogin == "" {
			return usage("-checks node needs -set-login")
		}
		prev := "0" // the EA starts without a login (node "default")
		for _, l := range strings.Split(*nodeLogins, ",") {
			if l == "" || strings.Trim(l, "0123456789") != "" {
				return usage("-node-logins: %q is not a login (digits, 0 = logged out)", l)
			}
			if nodeFor(l) == nodeFor(prev) {
				return usage("-node-logins: %q does not change the node id (%s)", l, nodeFor(l))
			}
			cfg.NodeLogins = append(cfg.NodeLogins, l)
			prev = l
		}
		cmdline := *setLogin
		cfg.SetLoginDesc = cmdline
		cfg.SetLogin = func(ctx context.Context, login string) error {
			cmd := exec.CommandContext(ctx, "sh", "-c", cmdline)
			cmd.Stdin = strings.NewReader(login + "\n")
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		}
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
		// clients and restart: another application on the same server.
		p.cfg.Dial = func() (*nats.Conn, error) { return nats.Connect(*natsURL, opts...) }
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
	// run closes the Server and connection current at its end (restart
	// replaces them); these close the first ones on the early returns.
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
