package main

import (
	"context"
	"flag"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/condrove10/gomql5/mt5/mt5test"
)

// accept parses args as the command line, opens the transport and returns
// the first EA's hello node ("" for direct). connect makes a fake EA reach
// the acceptor once it is open.
func accept(t *testing.T, args []string, connect func(srv acceptor)) string {
	t.Helper()
	fs := flag.NewFlagSet("basic", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o, err := parseFlags(fs, args)
	if err != nil {
		t.Fatal(err)
	}
	srv, closeConn, err := open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeConn)
	t.Cleanup(func() { srv.Close() })
	connect(srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	term, err := srv.Accept(ctx)
	if err != nil {
		t.Fatalf("%v: accept: %v", args, err)
	}
	defer term.Close()
	return term.Hello().Node
}

// No -transport: the example meets the EA on the NATS server.
func TestDefaultTransportIsNATS(t *testing.T) {
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	url := ns.ClientURL()

	node := accept(t, []string{"-nats-url", url}, func(acceptor) {
		ea := mt5test.NewNATS("n1")
		if err := ea.Connect(url); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea.Close() })
	})
	if node != "n1" {
		t.Fatalf("hello node = %q, want n1 (the NATS fake EA)", node)
	}
}

// -transport direct stays available: the EA dials -listen with the token.
func TestDirectTransportOptIn(t *testing.T) {
	t.Setenv("GOBRIDGE_TOKEN", "tok")
	node := accept(t, []string{"-transport", "direct", "-listen", "127.0.0.1:0"}, func(srv acceptor) {
		s, ok := srv.(interface{ Addr() net.Addr })
		if !ok {
			t.Fatalf("-transport direct opened %T, want a TCP listener", srv)
		}
		ea := mt5test.New("tok")
		if err := ea.Dial(s.Addr().String()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea.Close() })
	})
	if node != "" {
		t.Fatalf("hello node = %q, want none (direct)", node)
	}
}

func TestUnknownTransport(t *testing.T) {
	if _, _, err := open(options{transport: "grpc"}); err == nil {
		t.Fatal("-transport grpc: no error")
	}
}

// runNATSUsers starts a nats-server that wants credentials, as
// docker/nats/users.conf does: user "go" (password gp) and user "ea" (password
// ep) for the fake EA.
func runNATSUsers(t *testing.T) string {
	t.Helper()
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		Users: []*server.User{{Username: "go", Password: "gp"}, {Username: "ea", Password: "ep"}}})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	return ns.ClientURL()
}

// NATS_GO_USER unset: the example connects as user "go" with NATS_GO_PASS,
// the user the shipped nats.conf names. The server refuses a connection
// without credentials, so this fails if the example sends none.
func TestDefaultNATSUserIsGo(t *testing.T) {
	url := runNATSUsers(t)
	t.Setenv("NATS_GO_USER", "")
	t.Setenv("NATS_GO_PASS", "gp")
	eaURL := strings.Replace(url, "://", "://ea:ep@", 1)
	node := accept(t, []string{"-nats-url", url}, func(acceptor) {
		ea := mt5test.NewNATS("n1")
		if err := ea.Connect(eaURL); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ea.Close() })
	})
	if node != "n1" {
		t.Fatalf("hello node = %q, want n1 (the NATS fake EA)", node)
	}
}

// -listen is for -transport direct: an explicit -listen with the default nats
// transport is a usage error, as in apps/goldrec.
func TestListenWithNATSIsUsageError(t *testing.T) {
	fs := flag.NewFlagSet("basic", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	_, err := parseFlags(fs, []string{"-listen", "127.0.0.1:0"})
	const want = "-listen is for -transport direct"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("parseFlags(-listen) with nats: err = %v, want one containing %q", err, want)
	}
}
