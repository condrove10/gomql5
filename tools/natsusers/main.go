// Command natsusers writes the NATS users file docker/nats/nats.conf
// includes (docs/protocol.md, "Auth"): the Go user and one user per node,
// each limited to its own node's subjects (natsbridge.UsersConf).
//
//	NATS_EA_NODES="default 424242" go run ./tools/natsusers -o users.local.conf
//
// -nodes (default $NATS_EA_NODES) lists the nodes, separated by commas or
// spaces. The file holds no secret: node n's password is read by nats-server
// from $NATS_EA_PASS_<n> ('-' written as '_'), the Go user's from
// $NATS_GO_PASS. Mount it at /etc/nats/users.conf next to nats.conf.
// docker/nats/users.conf is this command's output for node "default".
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/condrove10/gomql5/mt5/natsbridge"
)

func main() {
	nodes := flag.String("nodes", os.Getenv("NATS_EA_NODES"), "nodes, separated by commas or spaces (default $NATS_EA_NODES)")
	out := flag.String("o", "", "output file (default stdout)")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "natsusers: unexpected argument %q\n", flag.Arg(0))
		os.Exit(2)
	}
	conf, err := natsbridge.UsersConf(natsbridge.ParseNodes(*nodes))
	if err != nil {
		fmt.Fprintln(os.Stderr, "natsusers:", err, "(set -nodes or NATS_EA_NODES)")
		os.Exit(2)
	}
	if *out == "" {
		fmt.Print(conf)
		return
	}
	if err := os.WriteFile(*out, []byte(conf), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "natsusers:", err)
		os.Exit(1)
	}
}
