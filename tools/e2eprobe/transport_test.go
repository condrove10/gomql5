package main

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/protocol"
)

// No -transport: the probe meets the EA on the NATS server (-nats-url).
func TestDefaultTransportIsNATS(t *testing.T) {
	url := runNATS(t, 0)
	ea := &natsEA{t: t, url: url, fault: eaOK}
	ea.connect("")
	t.Cleanup(ea.close)
	var out, errb strings.Builder
	rc := realMain([]string{"-nats-url", url, "-accept-wait", "5s", "-tick-wait", "5s"}, &out, &errb)
	if rc != 0 || !strings.Contains(out.String(), "NATS node="+node+" ") || !strings.HasSuffix(out.String(), "probe: ok\n") {
		t.Fatalf("exit %d, want 0 over NATS (node %s):\nstdout:\n%s\nstderr:\n%s", rc, node, out.String(), errb.String())
	}
}

// -transport direct stays available: the EA dials -listen with the token.
func TestDirectTransportOptIn(t *testing.T) {
	t.Setenv("GOBRIDGE_TOKEN", "tok")
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close() }) // a failed test must not block the probe
	done := make(chan int, 1)
	go func() {
		var errb strings.Builder
		rc := realMain([]string{"-transport", "direct", "-listen", "127.0.0.1:0", "-accept-wait", "5s", "-tick-wait", "5s"}, pw, &errb)
		if errb.Len() > 0 {
			t.Logf("stderr: %s", errb.String())
		}
		pw.Close()
		done <- rc
	}()
	var lines []string
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		l := sc.Text()
		lines = append(lines, l)
		// The listener is up: its address is in the waiting line.
		if _, addr, ok := strings.Cut(l, "waiting for GoBridge EA on "); ok && !strings.Contains(addr, "NATS") {
			ea := mt5test.New("tok")
			ea.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) {
				if err := ea.SendEvent("tick", tickData); err != nil {
					return nil, &protocol.Error{Code: -1, Message: err.Error()}
				}
				return true, nil
			}
			if err := ea.Dial(addr); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ea.Close() })
		}
	}
	if rc := <-done; rc != 0 || len(lines) == 0 || lines[len(lines)-1] != "probe: ok" {
		t.Fatalf("exit %d, want 0 over direct:\n%s", rc, strings.Join(lines, "\n"))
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

// NATS_GO_USER unset: the probe connects as user "go" with NATS_GO_PASS, the
// user the shipped nats.conf names. The server refuses a connection without
// credentials, so this fails if the probe sends none.
func TestDefaultNATSUserIsGo(t *testing.T) {
	url := runNATSUsers(t)
	t.Setenv("NATS_GO_USER", "")
	t.Setenv("NATS_GO_PASS", "gp")
	ea := &natsEA{t: t, url: strings.Replace(url, "://", "://ea:ep@", 1), fault: eaOK}
	ea.connect("")
	t.Cleanup(ea.close)
	var out, errb strings.Builder
	rc := realMain([]string{"-nats-url", url, "-accept-wait", "5s", "-tick-wait", "5s"}, &out, &errb)
	if rc != 0 || !strings.HasSuffix(out.String(), "probe: ok\n") {
		t.Fatalf("exit %d, want 0 as user go:\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errb.String())
	}
}

// -listen is for -transport direct: an explicit -listen with the default nats
// transport is a usage error (exit 2), as in apps/goldrec.
func TestListenWithNATSIsUsageError(t *testing.T) {
	var out, errb strings.Builder
	rc := realMain([]string{"-listen", "127.0.0.1:0", "-nats-url", "nats://127.0.0.1:1"}, &out, &errb)
	const want = "-listen is for -transport direct"
	if rc != 2 || !strings.Contains(errb.String(), want) {
		t.Fatalf("exit %d, want 2 with %q on stderr:\nstderr:\n%s", rc, want, errb.String())
	}
}
