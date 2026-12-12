package main

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/protocol"
)

// No -transport: the probe meets the EA on the NATS server (-nats-url) and
// ignores -listen.
func TestDefaultTransportIsNATS(t *testing.T) {
	url := runNATS(t, 0)
	ea := &natsEA{t: t, url: url, fault: eaOK}
	ea.connect("")
	t.Cleanup(ea.close)
	var out, errb strings.Builder
	rc := realMain([]string{"-nats-url", url, "-listen", "127.0.0.1:0", "-accept-wait", "5s", "-tick-wait", "5s"}, &out, &errb)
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
