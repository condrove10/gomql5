package main

// goldrec's transport flags, as a process: NATS is the default, direct an
// explicit opt-in, -listen belongs to direct only, and an empty address
// disables prices on either transport.

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	"github.com/condrove10/gomql5/mt5/mt5test"
	"github.com/condrove10/gomql5/protocol"
)

func TestListenIsForDirectOnly(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"listen with default transport", []string{"-listen=127.0.0.1:0"}, "-listen is for -transport direct"},
		{"empty listen with nats", []string{"-transport=nats", "-listen="}, "-listen is for -transport direct"},
		{"unknown transport", []string{"-transport=tcp"}, "want nats or direct"},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-ok.json", "-out=" + t.TempDir()}, c.args...)
			out, rc := goldrecProcess(t, args...)
			if rc != 1 || !strings.Contains(string(out), c.want) {
				t.Fatalf("rc=%d output=%s", rc, out)
			}
		})
	}
}

// Direct still needs GOBRIDGE_TOKEN; NATS does not read it (see
// TestNATSIsTheDefaultTransport, which runs with it empty).
func TestDirectNeedsToken(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-source=none", "-transport=direct", "-listen=127.0.0.1:0", "-duration=2s", "-out="+t.TempDir())
	cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1", "GOBRIDGE_TOKEN=")
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(string(out), "listen for EA: mt5: Config.Token is required") {
		t.Fatalf("err=%v output=%s", err, out)
	}
}

// An empty -nats-url disables prices, as an empty -listen does for direct.
func TestEmptyNATSURLDisablesPrices(t *testing.T) {
	dir := t.TempDir()
	out, rc := goldrecProcess(t, "-source=replay", "-replay=myfxbook/testdata/synthetic-outlook-ok.json", "-interval=1h",
		"-nats-url=", "-duration=200ms", "-out="+dir)
	if rc != 0 || !strings.Contains(string(out), `msg="prices disabled: empty address" transport=nats`) {
		t.Fatalf("rc=%d output=%s", rc, out)
	}
	if rs := runStart(t, dir); rs["prices_enabled"] != false {
		t.Fatalf("run_start: %v", rs)
	}
}

func TestNATSConnectFailureExitsOne(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "nats://" + ln.Addr().String()
	ln.Close() // nothing listens there now
	out, rc := goldrecProcess(t, "-source=none", "-nats-url="+url, "-duration=2s", "-out="+t.TempDir())
	if rc != 1 || !strings.Contains(string(out), "connect to NATS:") {
		t.Fatalf("rc=%d output=%s", rc, out)
	}
}

// With no -transport, goldrec connects to -nats-url as NATS_GO_USER (default
// "go") with NATS_GO_PASS, names its connection "goldrec", accepts the EA
// through the bridge, subscribes and records its ticks. GOBRIDGE_TOKEN is
// empty and the password never reaches the log.
func TestNATSIsTheDefaultTransport(t *testing.T) {
	const goPass = "go-secret-0x5f"
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		Users: []*server.User{{Username: "go", Password: goPass}, {Username: "ea", Password: "ea-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats-server not ready")
	}
	t.Cleanup(func() { ns.Shutdown(); ns.WaitForShutdown() })
	url := ns.ClientURL()

	ea := mt5test.NewNATS("777001")
	subscribed := make(chan struct{})
	var once sync.Once
	ea.Handlers["terminal_info"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"connected": true, "build": 6300}, nil
	}
	ea.Handlers["account_info"] = func(map[string]any) (any, *protocol.Error) {
		return map[string]any{"login": 777001, "server": "Broker-Live", "company": "C", "trade_allowed": true}, nil
	}
	ea.Handlers["symbol_select"] = func(map[string]any) (any, *protocol.Error) { return true, nil }
	ea.Handlers["symbol_info"] = func(map[string]any) (any, *protocol.Error) { return map[string]any{"name": "XAUUSD"}, nil }
	ea.Handlers["subscribe_ticks"] = func(map[string]any) (any, *protocol.Error) {
		once.Do(func() { close(subscribed) })
		return true, nil
	}
	if err := ea.Connect(url, nats.UserInfo("ea", "ea-pw")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ea.Close() })

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-source=none", "-nats-url="+url, "-duration=30s", "-out="+dir)
	cmd.Env = append(os.Environ(), "GOLDREC_TEST_RUN_MAIN=1", "NATS_GO_USER=", "NATS_GO_PASS="+goPass, "GOBRIDGE_TOKEN=")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			<-exited
		}
	})
	select {
	case <-subscribed:
	case err := <-exited:
		t.Fatalf("goldrec exited before subscribing: %v\n%s", err, out.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("no subscribe_ticks over NATS\n%s", out.String())
	}

	cz, err := ns.Connz(&server.ConnzOptions{Username: true})
	if err != nil {
		t.Fatal(err)
	}
	named := false
	for _, c := range cz.Conns {
		if c.Name == "goldrec" {
			named = true
			if c.AuthorizedUser != "go" {
				t.Fatalf("goldrec connected as %q, want go", c.AuthorizedUser)
			}
		}
	}
	if !named {
		t.Fatalf("no NATS connection named goldrec: %+v", cz.Conns)
	}

	if err := ea.SendEvent("tick", map[string]any{"symbol": "XAUUSD", "time_msc": int64(1762268400100), "bid": 4001.1, "ask": 4001.4}); err != nil {
		t.Fatal(err)
	}
	if err := ea.Flush(); err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !recorded(dir, "1762268400100") {
		select {
		case <-deadline.C:
			t.Fatalf("tick not recorded\n%s", out.String())
		case <-poll.C:
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := <-exited; err != nil {
		t.Fatalf("exit: %v\n%s", err, out.String())
	}
	log := out.String()
	if strings.Contains(log, goPass) || !strings.Contains(log, `msg="waiting for GoBridge EA" transport=nats`) {
		t.Fatalf("log:\n%s", log)
	}
	if rs := runStart(t, dir); rs["prices_enabled"] != true {
		t.Fatalf("run_start: %v", rs)
	}
}

// recorded reports whether prices.jsonl holds a whole line containing msc.
func recorded(dir, msc string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "prices.jsonl"))
	if err != nil {
		return false
	}
	for _, l := range strings.SplitAfter(string(b), "\n") {
		if strings.HasSuffix(l, "\n") && strings.Contains(l, `"provider_time_msc":`+msc) {
			return true
		}
	}
	return false
}

func runStart(t *testing.T, dir string) map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e map[string]any
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if e["kind"] == "run_start" {
			return e
		}
	}
	t.Fatal("no run_start event")
	return nil
}
