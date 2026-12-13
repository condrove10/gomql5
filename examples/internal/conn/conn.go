// Package conn holds the transport flags, the server setup and the capability
// list that the example commands share.
package conn

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5"
	"github.com/condrove10/gomql5/mt5/natsbridge"
)

// Options are the transport flags.
type Options struct {
	Transport string
	NATSURL   string
	Listen    string
}

// Register sets the transport flag defaults and binds them to o.
func (o *Options) Register(fs *flag.FlagSet) {
	fs.StringVar(&o.Transport, "transport", "nats", "how the EA reaches Go: nats (both meet on -nats-url) or direct (EA dials -listen)")
	fs.StringVar(&o.NATSURL, "nats-url", nats.DefaultURL, "NATS server for -transport nats (user NATS_GO_USER, default go; password NATS_GO_PASS)")
	fs.StringVar(&o.Listen, "listen", ":7788", "with -transport direct only: address the GoBridge EA dials")
}

// Validate rejects -listen with the NATS transport, as examples/basic does.
func (o *Options) Validate(fs *flag.FlagSet) error {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "listen" })
	if o.Transport == "nats" && set {
		return errors.New("-listen is for -transport direct; with -transport nats the EA reaches the command through -nats-url")
	}
	return nil
}

// Open starts the Go side of the transport, waits for the EA and returns the
// terminal. close releases the terminal, the server and the NATS connection.
func (o *Options) Open(ctx context.Context) (term *mt5.Terminal, closeAll func(), err error) {
	switch o.Transport {
	case "nats":
		user := os.Getenv("NATS_GO_USER")
		if user == "" {
			user = "go"
		}
		nc, err := nats.Connect(o.NATSURL, nats.UserInfo(user, os.Getenv("NATS_GO_PASS")))
		if err != nil {
			return nil, nil, err
		}
		s, err := natsbridge.NewServer(nc, natsbridge.Config{})
		if err != nil {
			nc.Close()
			return nil, nil, err
		}
		log.Printf("waiting for GoBridge EA on NATS %s", nc.ConnectedUrlRedacted())
		term, err = s.Accept(ctx)
		if err != nil {
			s.Close()
			nc.Close()
			return nil, nil, err
		}
		return term, func() { term.Close(); s.Close(); nc.Close() }, nil
	case "direct":
		s, err := mt5.Listen(o.Listen, mt5.Config{Token: os.Getenv("GOBRIDGE_TOKEN")})
		if err != nil {
			return nil, nil, err
		}
		log.Printf("waiting for GoBridge EA on %s", s.Addr())
		term, err = s.Accept(ctx)
		if err != nil {
			s.Close()
			return nil, nil, err
		}
		return term, func() { term.Close(); s.Close() }, nil
	default:
		return nil, nil, fmt.Errorf("-transport %q: want nats or direct", o.Transport)
	}
}

// Capability is one action and whether the terminal and the account allow it.
type Capability struct {
	Name    string `json:"name"`
	Allowed bool   `json:"allowed"`
	Why     string `json:"why"`
}

// Capabilities lists the actions this bridge can do now, with the terminal and
// account flags that decide each one.
func Capabilities(ti mt5.TerminalInfo, ai mt5.AccountInfo) []Capability {
	stream := ti.Connected
	trade := ti.Connected && ti.TradeAllowed && ti.EATradeAllowed && ai.TradeAllowed
	return []Capability{
		{Name: "read account, terminal and market data", Allowed: ti.Connected,
			Why: blocker("terminal not connected", !ti.Connected)},
		{Name: "stream ticks (subscribe_ticks)", Allowed: stream,
			Why: blocker("terminal not connected", !stream)},
		{Name: "check and send orders", Allowed: trade,
			Why: joinBlockers(
				"terminal trade not allowed", "EA trade not allowed", "account trade not allowed",
				!ti.TradeAllowed, !ti.EATradeAllowed, !ai.TradeAllowed)},
	}
}

// TradeMode names ACCOUNT_TRADE_MODE.
func TradeMode(mode int) string {
	switch mode {
	case mt5.AccountTradeModeDemo:
		return "demo"
	case mt5.AccountTradeModeContest:
		return "contest"
	case mt5.AccountTradeModeReal:
		return "real"
	default:
		return fmt.Sprintf("%d", mode)
	}
}

// blocker names one reason, or returns "ready" when the flag is set.
func blocker(why string, blocked bool) string {
	if blocked {
		return why
	}
	return "ready"
}

// joinBlockers joins the names of the flags that block an action.
func joinBlockers(a, b, c string, ba, bb, bc bool) string {
	out := ""
	for _, x := range []struct {
		name string
		bad  bool
	}{{a, ba}, {b, bb}, {c, bc}} {
		if !x.bad {
			continue
		}
		if out != "" {
			out += "; "
		}
		out += x.name
	}
	if out == "" {
		return "ready"
	}
	return out
}
