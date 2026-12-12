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
// -live (scripts/e2e.sh --account; not with node) runs right after the first
// tick, against a terminal with a broker account: the EA ends on node
// -expect-node (NATS; default the login, after a "default" node while the
// terminal logs in), the hello and account_info name the expected login on
// -expect-server, and goldrec's live classifier (record.CheckLive, as
// goldrec -check-live) sees -live-fresh fresh ticks, all within -live-budget
// of the probe's start. The expected login comes from $MT5_LOGIN, never from
// argv (every user on the host sees argv), and every output line has it
// replaced by "<login>". What the check records goes to -live-dir in
// goldrec's file format. It prints "live: ok login=<login> server=... node=...".
//
// Each passed check prints "<check>: ok ...", then "probe: ok" (exit 0). A
// failure prints "probe: FAIL <check>: <reason>" (exit 1).
//
//	NATS_GO_PASS=p e2eprobe -nats-url nats://127.0.0.1:4222 \
//	    -checks large,reconnect -disrupt 'docker restart -t 10 my-nats'
//	e2eprobe -checks node,clients,restart \
//	    -set-login 'docker exec -i my-mt5 sh -c "cat >/path/login.txt"'
//	GOBRIDGE_TOKEN=t e2eprobe -transport direct -listen 127.0.0.1:7788 -checks large
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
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
	listen := fs.String("listen", ":7788", "with -transport direct only: address the GoBridge EA dials; setting it with -transport nats is a usage error")
	transport := fs.String("transport", "nats", "nats (the default) or direct")
	natsURL := fs.String("nats-url", nats.DefaultURL, "NATS server (-transport nats; user NATS_GO_USER, default go; password NATS_GO_PASS)")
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
	fs.BoolVar(&cfg.Live, "live", false, "the terminal has a broker account: the live check (login from $MT5_LOGIN, never argv)")
	fs.StringVar(&cfg.ExpectServer, "expect-server", "", "the trade server account_info and the hello must name (live)")
	expectNode := fs.String("expect-node", "", "the node the EA must end on (live, -transport nats; default the login)")
	fs.DurationVar(&cfg.LiveBudget, "live-budget", time.Minute, "from the probe's start: node, identity and the fresh ticks (live)")
	fs.IntVar(&cfg.LiveFresh, "live-fresh", 1, "fresh ticks required, the cached quote not counted (live)")
	fs.DurationVar(&cfg.LivePoll, "live-poll", 2*time.Second, "account_info/terminal_info/ping period (live)")
	fs.DurationVar(&cfg.MaxLag, "max-lag", time.Minute, "how far behind the broker's clock the newest fresh tick may arrive (live, goldrec L7)")
	fs.StringVar(&cfg.LiveDir, "live-dir", "", "directory for the live check's records, goldrec's format (live)")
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
	listenSet := false
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "listen" })
	if *transport == "nats" && listenSet {
		return usage("-listen is for -transport direct; with -transport nats the EA reaches the probe through -nats-url")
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
	if cfg.Live {
		l := os.Getenv("MT5_LOGIN")
		n, err := strconv.ParseInt(l, 10, 64)
		if l == "" || strings.Trim(l, "0123456789") != "" || err != nil || n <= 0 {
			return usage("-live needs MT5_LOGIN in the environment: a login (digits, not 0)")
		}
		cfg.ExpectLogin = n
		switch {
		case cfg.ExpectServer == "":
			return usage("-live needs -expect-server")
		case cfg.LiveDir == "":
			return usage("-live needs -live-dir")
		case cfg.Node:
			return usage("-live and -checks node exclude each other (node sets fake logins)")
		case cfg.LiveFresh < 1 || cfg.LivePoll <= 0 || cfg.MaxLag <= 0 || cfg.LiveBudget <= 0:
			return usage("-live-fresh, -live-poll, -max-lag and -live-budget must be positive")
		}
		if *transport == "nats" {
			cfg.ExpectNode = *expectNode
			if cfg.ExpectNode == "" {
				cfg.ExpectNode = nodeFor(l)
			}
		}
	} else if cfg.ExpectServer != "" || *expectNode != "" || cfg.LiveDir != "" {
		return usage("-expect-server, -expect-node and -live-dir need -live")
	}
	cfg.Start = time.Now()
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
	fail := func(w io.Writer, err error) int { return failMasked(w, p, err) }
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
		user := os.Getenv("NATS_GO_USER")
		if user == "" {
			user = "go"
		}
		opts := []nats.Option{nats.MaxReconnects(-1), nats.ReconnectWait(500 * time.Millisecond),
			nats.UserInfo(user, os.Getenv("NATS_GO_PASS"))}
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

func failMasked(w io.Writer, p *probe, err error) int {
	fmt.Fprintln(w, p.mask(fmt.Sprintf("probe: FAIL %v", err)))
	return 1
}
